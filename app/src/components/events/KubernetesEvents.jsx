import { useState, useEffect, useMemo, useRef } from 'react';
import { useRouter } from 'next/router';
import PropTypes from 'prop-types';
import RefreshButton from '@shared/buttons/RefreshButton';
import { Box } from '@mui/material';
import { FiArrowRight } from 'react-icons/fi';
import { MdOutlineCategory } from 'react-icons/md';

// DS V2 primitives
import ListingLayout from '@ui/ListingLayout';
import { Button as DsButton } from '@ui/Button';
import { Switch as DsSwitch } from '@ui/Switch';
import ToggleGroup from '@ui/ToggleGroup';
import SeverityIcon from '@ui/SeverityIcon';
import NBStatusBadge from '@shared/widgets/NBStatusBadge';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';

// DS V2 compositions / format / widgets
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import TicketLink from '@shared/links/TicketLink';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import AlertStatusBadge from '@shared/widgets/AlertStatusBadge';
import { toast as snackbar } from '@ui/Toast';
import TriageScore from '@shared/widgets/TriageScore';
import NotificationsPausedBadge from '@shared/widgets/NotificationsPausedBadge';
import Chip from '@ui/Chip';
import RecordOnlyChip from '@components/events/RecordOnlyChip';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import { isRollingShortcut } from '@shared/widgets/dateRangeShortcuts';

// MUI icons used by the toolbar action cluster
import IosShareOutlinedIcon from '@mui/icons-material/IosShareOutlined';
import DownloadButton from '@shared/buttons/DownloadButton';

// TODO(ds-migration): no v2 yet — track in V2_GAPS follow-up
// Dynamic import breaks the mutual dependency with KubernetesTable.
import dynamic from 'next/dynamic';
const KubernetesTable = dynamic(() => import('@components/k8s/common/KubernetesTable'));
import ClusterNameWithRegion from '@components/k8s/common/ClusterNameWithRegion';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import Chart from '@ui/Chart';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import PRLink from '@shared/links/PRLink';
import { Link } from '@ui/Link';
import SafeIcon from '@shared/icons/SafeIcon';
import Tooltip from '@ui/Tooltip';
import EventClassifyModal from './EventClassifyModal';
import ResourceTagFilter from './ResourceTagFilter';

// API & Utils
import k8sApi from '@api1/kubernetes';
import ticketsApi from '@api1/tickets';
import apiUser from '@api1/user';
import { getDateString, getLast24Hrs } from '@lib/datetime';
import { hasWriteAccess, canCreateTicket, getCurrentTenant, getUserSession } from '@lib/auth';
import {
  safeJSONParse,
  titleCaseForAggregationKey,
  syncFilterFromQuery,
  toSeverityLevel,
  EXCLUDED_TRIAGE_AGGREGATION_KEYS,
  ALERT_STATUS_OPTIONS,
  deriveGroupAlertStatus,
} from 'src/utils/common';
import { applyFiltersOnRouter } from '@lib/router';
import { parseLabelFilter } from '@lib/eventSearch';
import { action } from 'src/utils/actionStyles';
import { ds } from 'src/utils/colors';

import { useEventCloudFilter } from '@hooks/useCloudFilters';

// Assets
import TicketsIcon from '@assets/sidebar-icon/tickets-icon.svg';
import { infoIcon } from '@assets';
import { TRIAGE_SCORE_INFO, getTriageStatusTooltip } from '@api1/triage';
import useKubernetesEventFilters from '@hooks/useKubernetesEventFilters';
import { readPersistedFilters, writePersistedFilters } from '@hooks/usePersistedFilters';
import WorkflowIcon from '@assets/WorkflowIcon';

// localStorage key for the Troubleshoot Events tab. Bump the suffix when the
// shape of persisted filter values changes so old entries are ignored.
export const TROUBLESHOOT_EVENTS_FILTER_STORAGE_KEY = 'troubleshoot:events:filters:v1';

// Scoped by tenant: cached filters (namespace, account, etc.) from one tenant
// are meaningless after switching to another. Exported so callers clearing
// this storage (e.g. the widget drill-down reset) build the same key this
// component reads/writes, instead of drifting from it.
export const getTroubleshootEventsFilterStorageKey = (tenantId) => (tenantId ? `${TROUBLESHOOT_EVENTS_FILTER_STORAGE_KEY}:${tenantId}` : null);

// A rolling shortcut ("Last 24 Hours", ...) is rehydrated by recomputing from `now`
// instead of restoring stale absolute timestamps. `isRollingShortcut` is the picker's
// own test, so this never drifts from it. Calendar shortcuts (Current Week, Current
// Month, Last Month) are not rolling — their saved absolute bounds are restored as-is.
const resolveEffectiveRange = (range) => {
  const shortcut = range?.shortcutClickTime;
  if (typeof shortcut === 'number' && isRollingShortcut(shortcut)) {
    const now = Date.now();
    return { startDate: now - shortcut, endDate: now };
  }
  return { startDate: range?.startDate, endDate: range?.endDate };
};

// Distinct line colors for the multi-account trend chart, cycled by account index.
const TREND_SERIES_COLORS = ['#2f7af0', '#f5b400', '#e5484d', '#16a34a', '#9333ea', '#0891b2', '#db2777', '#65a30d'];

const DEFAULT_TABLE_COLUMNS = [
  {
    name: 'Triage Score',
    width: '10%',
    // The stacked cell's widest line — chip + label + chevron + the Score line's info
    // icon — needs ~120px. Without a floor the resize hook happily allots it 10% (~74px)
    // and the trigger wraps mid-label.
    minWidth: 120,
    align: 'left',
    defaultVisible: true,
    info: TRIAGE_SCORE_INFO,
  },
  {
    name: 'Source Severity',
    width: '8%',
    align: 'center',
    defaultVisible: true,
    mandatory: true,
    info: "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds",
    infoPlacement: 'top-start',
  },
  {
    name: 'Application',
    width: '18%',
    align: 'left',
    truncate: 'clamp-2',
    defaultVisible: true,
    // Always-on: without the Application column rows lose the context that
    // makes the other columns interpretable, so it can't be deselected — same
    // treatment as Severity / Alert Status / Action.
    mandatory: true,
    info: 'The resource or workload this event belongs to.',
  },
  {
    name: 'Message',
    width: '20%',
    align: 'left',
    truncate: 'clamp-2',
    defaultVisible: true,
    // Always-on for the same reason as Application — the event message is core
    // to understanding each row, so it stays locked in the column selector.
    mandatory: true,
    info: 'The alert message as received from the source system.',
  },
  { name: 'Event Type', width: '11%', align: 'left', defaultVisible: false },
  {
    name: 'Alert Status',
    width: '11%',
    align: 'center',
    defaultVisible: true,
    mandatory: true,
    info: 'Current alert state from your source system. Reflects whether the alert is still firing.',
  },
  {
    name: 'Triage Status',
    width: '10%',
    align: 'center',
    defaultVisible: false,
    component: (
      <Tooltip
        variant='interactive'
        title='Triage Status'
        desc="Your team's response to this issue. Update it as you investigate, escalate, or resolve. To handle matching issues automatically, go to"
        linkText='Triage Rules →'
        linkUrl='/troubleshoot#all-events/triage-rules'
        placement='top'
      >
        <Box component='span' sx={{ cursor: 'default', display: 'inline-flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
          Triage Status
          <Box component='span' sx={{ position: 'relative', top: ds.space[0], opacity: '50%' }}>
            <SafeIcon src={infoIcon} alt='info' width={12} height={14} />
          </Box>
        </Box>
      </Tooltip>
    ),
  },
  { name: 'Action', width: '12%', size: 'sm', align: 'right', exportEnabled: false, defaultVisible: true, mandatory: true },
];

const getValidParam = (param, defaultValue = null) => {
  if (!param || param === 'undefined' || param === 'null' || param === '' || param === undefined || param === null) {
    return defaultValue;
  }
  return param;
};

// Ensures the selected value from URL is included in dropdown options even if not returned by API
const normalizeOptionValue = (entry) => {
  if (entry == null) return null;
  if (typeof entry === 'string' || typeof entry === 'number' || typeof entry === 'boolean') return entry;
  return entry.value ?? entry.label ?? null;
};

const ensureSelectedInOptions = (options = [], selectedValue) => {
  if (selectedValue == null || selectedValue === '') return options;
  const selectedValues = (Array.isArray(selectedValue) ? selectedValue : [selectedValue])
    .map(normalizeOptionValue)
    .filter((v) => v != null && v !== '');
  if (selectedValues.length === 0) return options;

  const existingValues = new Set(options.map(normalizeOptionValue).filter((v) => v != null && v !== ''));
  const missing = selectedValues.filter((v) => !existingValues.has(v));
  if (missing.length === 0) return options;

  const isStringArray = options.length === 0 || options.every((o) => typeof o === 'string');
  return [...options, ...missing.map((v) => (isStringArray ? v : { label: String(v), value: v }))];
};

const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

// Troubleshoot Events tab view modes. 'all' = every event row; 'grouped' folds
// same-subject incident children under their leader (#34655); 'unique' collapses
// to one row per fingerprint (same table, fed from a fingerprint-level grouping
// query so its count matches the briefing's "Issues you could see").
const VIEW_MODE_OPTIONS = [
  {
    value: 'all',
    label: 'All',
    tooltip: 'One row per event. The same alert firing repeatedly shows a row each time.',
  },
  {
    value: 'grouped',
    label: 'Grouped',
    tooltip:
      'Related alerts on one subject at the same time folded under a single leading event (e.g. OOMKilled + CrashLoopBackOff on the same pod → one row).',
  },
  {
    value: 'unique',
    label: 'Unique',
    tooltip: 'One row per distinct issue — repeat firings collapsed by fingerprint. Matches the “Issues you could see” count above.',
  },
];

// 'unique' view: group by fingerprint only (tenant_id/account_id never split a
// fingerprint), so COUNT(DISTINCT ...) equals the briefing's DISTINCT-fingerprint
// count. Do NOT add source/aggregation_key to the key — they vary within a
// fingerprint and would inflate the count; read aggregation_key from
// distinct_aggregation_key instead. The grouping engine only returns columns
// that are in the group key or an aggregate (latest_/distinct_/count_/max_).
const UNIQUE_GROUP_BY = ['tenant_id', 'account_id', 'fingerprint'];
const UNIQUE_COLS = [
  'tenant_id',
  'account_id',
  'fingerprint',
  'distinct_aggregation_key',
  'latest_event_id',
  'latest_title',
  'latest_computed_priority',
  'latest_priority',
  'latest_computed_score',
  'latest_score_factors',
  'latest_score_confidence',
  'latest_nb_status',
  'latest_snoozed_until',
  'distinct_status',
  'distinct_subject_name',
  'distinct_subject_namespace',
  'count_subject_name',
  'max_created_at',
  'fingerprint_first_seen_at',
  'is_new_issue',
];
const UNIQUE_SORT_MAP = { computed_score: 'latest_computed_score', created_at: 'max_created_at', starts_at: 'max_created_at' };

const asJsonArray = (value) => {
  if (Array.isArray(value)) {
    return value;
  }
  const parsed = safeJSONParse(value);
  return Array.isArray(parsed) ? parsed : [];
};
const firstOfJson = (value) => asJsonArray(value)[0];

// One fingerprint-grouped row -> the flat event shape buildRowData expects.
// Fields that vary within a fingerprint show the latest occurrence, or a
// "N workloads" summary when the fingerprint spans several subjects.
const mapUniqueRowToEvent = (g) => {
  const multiSubject = (g.count_subject_name || 0) > 1;
  const statusArr = asJsonArray(g.distinct_status);
  return {
    id: g.latest_event_id,
    account_id: g.account_id,
    fingerprint: g.fingerprint,
    title: g.latest_title,
    aggregation_key: firstOfJson(g.distinct_aggregation_key),
    priority: g.latest_priority,
    computed_priority: g.latest_computed_priority,
    computed_score: g.latest_computed_score,
    score_factors: g.latest_score_factors,
    score_confidence: g.latest_score_confidence,
    nb_status: g.latest_nb_status,
    snoozed_until: g.latest_snoozed_until,
    status: deriveGroupAlertStatus(statusArr),
    created_at: g.max_created_at,
    starts_at: g.max_created_at,
    subject_name: multiSubject ? `${g.count_subject_name} workloads` : firstOfJson(g.distinct_subject_name),
    subject_namespace: multiSubject ? undefined : firstOfJson(g.distinct_subject_namespace),
    is_new_issue: g.is_new_issue,
    fingerprint_first_seen_at: g.fingerprint_first_seen_at,
    incident_member_count: 0,
  };
};
const NB_STATUS_FILTER = [
  { value: 'OPEN', label: 'Open' },
  { value: 'ACTION_REQUIRED', label: 'Action Required' },
  { value: 'SNOOZED', label: 'Snoozed' },
  { value: 'SUPPRESSED', label: 'Suppressed' },
  { value: 'DROPPED', label: 'Dropped' },
  { value: 'DUPLICATE', label: 'Duplicate' },
  { value: 'RESOLVED', label: 'Resolved' },
];

const KubernetesEventsTable = ({
  accountId,
  recordsPerPage,
  defaultQuery = {},
  enableFilters = true,
  disabledFilters = [],
  enableTrendChart = false,
  heading: _heading = 'All Events',
  tableColumns: initialTableColumns = DEFAULT_TABLE_COLUMNS,
  stickyColumnIndex = '',
  resource_ids = [],
  showTimeFilter = true,
  hideScopeFilters = false,
  isTroubleshootPage = false,
  showEventTypeColumn = false,
  // Members view (#34655): only events linked under this leader — used by the
  // Triage Inbox 'Grouped Alerts' drill-down.
  incidentLeaderId = '',
}) => {
  const router = useRouter();

  // Persist filter selections only on the Troubleshoot Events tab. Sidebar nav
  // strips query params (layout/index.jsx forces /troubleshoot#all-events), so
  // localStorage is what survives a "leave + come back" round-trip. All other
  // call sites (PodsDetails, KubernetesTable expand, SLO configs, threshold
  // evidence) keep the legacy URL-only behavior.
  // Scoped by tenant: cached filters (namespace, account, etc.) from one tenant
  // are meaningless after switching to another, so each tenant gets its own key.
  // withAuth (the shared PageLayout every page is wrapped in) blocks rendering
  // until the session resolves, so getCurrentTenant() is already populated here.
  const tenantId = getCurrentTenant()?.id;
  const persistKey = isTroubleshootPage ? getTroubleshootEventsFilterStorageKey(tenantId) : null;
  // Read once on mount; precedence is URL query > localStorage > component default.
  const persisted = useMemo(() => readPersistedFilters(persistKey), [persistKey]);

  const showEllipsis = true;
  const statusFilter = ALERT_STATUS_OPTIONS.map(({ value, label }) => ({ value, label }));
  const priorityFilter = [
    { value: 'HIGH', label: 'High' },
    { value: 'MEDIUM', label: 'Medium' },
    { value: 'DEBUG', label: 'Debug' },
    { value: 'LOW', label: 'Low' },
    { value: 'INFO', label: 'Info' },
  ];
  // Nubi's own rank, distinct from `priorityFilter` above (the source system's
  // severity). The Troubleshoot briefing drills down on this.
  const nubiRankFilter = [
    { value: 'P0', label: 'P0' },
    { value: 'P1', label: 'P1' },
    { value: 'P2', label: 'P2' },
    { value: 'P3', label: 'P3' },
    { value: 'P0,P1', label: 'P0–P1 (urgent)' },
  ];
  const sortByOptions = [
    { value: 'created_at', label: 'Time' },
    { value: 'computed_score', label: 'Triage Score' },
  ];
  const kubernetesEventsTable = 'kubernetesEventsTable';

  const getInitialTime = () => {
    const startTime = getValidParam(router.query.start_time);
    const endTime = getValidParam(router.query.end_time);

    if (startTime && endTime) {
      const urlShortcut = Number(getValidParam(router.query.time_shortcut));
      if (!isTroubleshootPage && Number.isFinite(urlShortcut) && isRollingShortcut(urlShortcut)) {
        const now = Date.now();
        return { startDate: now - urlShortcut, endDate: now, shortcutClickTime: urlShortcut };
      }
      return { startDate: parseInt(startTime), endDate: parseInt(endTime) };
    } else if (defaultQuery?.startTime && defaultQuery?.endTime) {
      return { startDate: defaultQuery.startTime, endDate: defaultQuery.endTime };
    }
    // Persisted relative shortcut → recompute from now to avoid serving stale
    // absolute timestamps. Custom (non-shortcut) absolute ranges are only
    // restored if the saved end date is still in the past 30 days; older
    // saved ranges fall through to the per-page default.
    const persistedShortcut = persisted?.shortcutClickTime;
    if (typeof persistedShortcut === 'number' && isRollingShortcut(persistedShortcut)) {
      const now = Date.now();
      return { startDate: now - persistedShortcut, endDate: now, shortcutClickTime: persistedShortcut };
    }
    if (
      typeof persisted?.startDate === 'number' &&
      typeof persisted?.endDate === 'number' &&
      Date.now() - persisted.endDate < 30 * 24 * 60 * 60 * 1000
    ) {
      return { startDate: persisted.startDate, endDate: persisted.endDate };
    }
    return { startDate: getLast24Hrs().getTime(), endDate: new Date().getTime(), shortcutClickTime: 24 * 60 * 60 * 1000 };
  };

  const getInitialAggregationKey = () => {
    let selectedKeys = [];
    const aggregationKey = getValidParam(router.query.eventAggregationKey || router.query.aggregation_key || defaultQuery?.aggregation_key);

    if (aggregationKey) {
      if (Array.isArray(aggregationKey)) {
        selectedKeys = aggregationKey.filter((e) => getValidParam(e)).map((e) => ({ value: e }));
      } else if (typeof aggregationKey === 'string') {
        selectedKeys = aggregationKey
          .split(',')
          .filter((e) => getValidParam(e))
          .map((e) => ({ value: e }));
      }
    }
    if (selectedKeys.length === 0 && Array.isArray(persisted?.aggregationKey)) {
      selectedKeys = persisted.aggregationKey.filter((v) => v != null && v !== '').map((v) => ({ value: v }));
    }
    return selectedKeys;
  };

  // --- Component State ---
  const troubleshootColumns = useMemo(
    () => [
      {
        name: 'Triage Score',
        width: '10%',
        minWidth: 120,
        align: 'left',
        info: TRIAGE_SCORE_INFO,
      },
      {
        name: 'Source Severity',
        width: '9%',
        align: 'center',
        info: "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds",
        infoPlacement: 'top-start',
      },
      {
        name: 'Application',
        width: '18%',
        align: 'left',
        truncate: 'clamp-2',
        info: 'The resource or workload this event belongs to.',
      },
      {
        name: 'Message',
        width: '28%',
        align: 'left',
        truncate: 'clamp-2',
        info: 'The alert message as received from the source system.',
      },
      {
        name: 'Alert Status',
        sortEnabled: true,
        width: '12%',
        align: 'center',
        info: 'Current alert state from your source system. Reflects whether the alert is still firing.',
      },
      {
        name: 'Triage Status',
        width: '11%',
        align: 'center',
        component: (
          <Tooltip
            variant='interactive'
            title='Triage Status'
            desc="Your team's response to this issue. Update it as you investigate, escalate, or resolve. To handle matching issues automatically, go to"
            linkText='Triage Rules →'
            linkUrl='/troubleshoot#all-events/triage-rules'
            placement='top'
          >
            <Box component='span' sx={{ cursor: 'default', display: 'inline-flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
              Triage Status
              <Box component='span' sx={{ position: 'relative', top: ds.space[0], opacity: '50%' }}>
                <SafeIcon src={infoIcon} alt='info' width={12} height={14} />
              </Box>
            </Box>
          </Tooltip>
        ),
      },
      { name: 'Action', width: '12%', size: 'sm', align: 'right', exportEnabled: false },
    ],
    []
  );
  // Aggregate views (Pod Errors "All", Node Errors, All Events) mix several
  // error types in one table, so the Event Type column has to be on for the
  // rows to be tellable apart. It is `defaultVisible: false` otherwise because
  // a single-aggregation-key view repeats the same value on every row.
  const resolvedInitialColumns = useMemo(
    () =>
      showEventTypeColumn
        ? initialTableColumns.map((col) => (col?.name === 'Event Type' ? { ...col, defaultVisible: true } : col))
        : initialTableColumns,
    [initialTableColumns, showEventTypeColumn]
  );
  const [tableColumns, setTableColumns] = useState(() => (isTroubleshootPage ? troubleshootColumns : resolvedInitialColumns));
  const [data, setData] = useState([]);
  const [totalCount, setTotalCount] = useState(0);
  const [loading, setLoading] = useState(false);
  const [currentPage, setCurrentPage] = useState(0);
  const [rowsPerPage, setRowsPerPage] = useState(() => recordsPerPage ?? apiUser.getUserPreferencesTablePageSize());

  // Selections — precedence: explicit prop / defaultQuery > URL query > persisted > built-in default
  const [selectedAccountId, setSelectedAccountId] = useState(() => {
    const raw = accountId || router.query.accountIds;
    if (raw) return String(raw).split(',').filter(Boolean);
    if (Array.isArray(persisted?.accountId) && persisted.accountId.length > 0) return persisted.accountId;
    return [];
  });
  const [selectedNamespace, setSelectedNamespace] = useState(
    () => defaultQuery?.namespace ?? getValidParam(router?.query?.namespace) ?? getValidParam(router?.query?.eventNamespace) ?? persisted?.namespace
  );
  const [selectedWorkload, setSelectedWorkload] = useState(
    () =>
      defaultQuery?.workloadName ??
      defaultQuery?.subjectName ??
      getValidParam(router?.query?.eventSubjectName || router?.query?.subject_name, '') ??
      persisted?.workload ??
      ''
  );
  const [selectedSubjectType, setSelectedSubjectType] = useState(() => getValidParam(router.query.eventSubjectType) ?? persisted?.subjectType);
  const [selectedAggregationKey, setSelectedAggregationKey] = useState(() => getInitialAggregationKey());
  const [selectedPriority, setSelectedPriority] = useState(
    () => defaultQuery?.eventPriority ?? getValidParam(router.query.eventPriority) ?? persisted?.priority
  );
  const [selectedNubiRank, setSelectedNubiRank] = useState(
    () => defaultQuery?.eventComputedPriority ?? getValidParam(router.query.eventComputedPriority) ?? persisted?.computedPriority
  );
  const [selectedDateRange, setSelectedDateRange] = useState(() => getInitialTime());
  const [selectedStatus, setSelectedStatus] = useState(() => {
    const initialStatus =
      defaultQuery?.eventStatus ?? getValidParam(router.query.eventStatus || router.query.status) ?? persisted?.status ?? undefined;
    // 'ALL' is the summary-widget drill-down sentinel for "every status": clear the
    // status filter so the list matches the all-status card count.
    return initialStatus === 'ALL' ? undefined : initialStatus;
  });
  const [selectedSource, setSelectedSource] = useState([]);
  const [selectedServiceName, setSelectedServiceName] = useState(() => persisted?.serviceName ?? '');
  const [selectedEventName, setSelectedEventName] = useState(() => persisted?.eventName ?? '');
  const [searchByLabel, setSearchByLabel] = useState('');
  const [appliedSearchByLabel, setAppliedSearchByLabel] = useState('');
  // Free-text message search. Raw input vs the applied value that actually drives
  // the refetch (mirrors the searchByLabel / appliedSearchByLabel pattern), seeded
  // from the URL so the filter survives reload / share.
  // getValidParam can return an array when the URL carries duplicate keys
  // (?messageSearch=a&messageSearch=b); normalize to the first string so a
  // later `.trim()` can't throw.
  const initialMessageSearch = (() => {
    const param = getValidParam(router.query.messageSearch);
    return (Array.isArray(param) ? param[0] : param) || '';
  })();
  const [searchByMessage, setSearchByMessage] = useState(initialMessageSearch);
  const [appliedSearchByMessage, setAppliedSearchByMessage] = useState(initialMessageSearch);
  const [selectedNbStatus, setSelectedNbStatus] = useState([]);
  // `sortBy` in the URL is shared with the Triage Inbox, whose values ('Count',
  // 'Priority', ...) are not event columns — sorting by one fails the query and
  // leaves the table empty, including the Inbox's own row drill-down. Accept
  // only this table's own options, as the Inbox does for its key.
  const [selectedSortBy, setSelectedSortBy] = useState(() => {
    const validSortBy = sortByOptions.map((o) => o.value);
    return [getValidParam(router.query.sortBy), persisted?.sortBy].find((v) => validSortBy.includes(v)) || 'created_at';
  });
  const [selectedIssueType, setSelectedIssueType] = useState(() => getValidParam(router.query.issueType) || persisted?.issueType || 'all');
  // Events view mode: 'all' | 'grouped' | 'unique'. Default 'all'. Seeded from
  // ?eventsView so the briefing "Issues you could see" tile can deep-link
  // straight to 'unique' without leaving the Events tab. 'grouped' folds
  // same-subject incident children (#34655); 'unique' keeps this same table but
  // feeds it one row per fingerprint (see the fetch branch in listEvents).
  const [viewMode, setViewMode] = useState(() => (['grouped', 'unique'].includes(router.query.eventsView) ? router.query.eventsView : 'all'));

  // UI Toggles & Popups
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState({});
  const [showTrendChart, setShowTrendChart] = useState(enableTrendChart);
  const [trendChartData, setTrendChartData] = useState({ data: [], labels: [], accountIds: [], chartColors: [] });
  const [isTrendChartLoading, setIsTrendChartLoading] = useState(false);
  const [selectedEvent, setSelectedEvent] = useState({});
  const [isClassifyModalOpen, setIsClassifyModalOpen] = useState(false);
  const [dateDisplayNonce, setDateDisplayNonce] = useState(0);

  // --- Hooks ---

  // Custom Hook for Filters
  const { accounts, accountType, namespaceFilter, workloadFilter, subjectTypeFilter, aggregationKeyFilter, sourceFilter, isOptionsLoading } =
    useKubernetesEventFilters({
      selectedAccountId,
      isTroubleshootPage,
      enableFilters,
      disabledFilters,
      resource_ids,
      selectedNamespace,
      selectedWorkload,
      startTime: new Date(selectedDateRange.startDate).toISOString(),
      endTime: new Date(selectedDateRange.endDate).toISOString(),
    });

  // Resolve the trend chart's account ids -> display names reactively. Falls
  // back to the generic "Events" (not the raw id) when the account isn't in the
  // options list, e.g. on the account-scoped details page. Doing it here (vs in
  // the fetch effect) keeps `accounts` out of that effect's deps so the
  // groupings aren't refetched every time the accounts list resolves.
  const trendChartLabels = useMemo(
    () =>
      (trendChartData.accountIds || []).map((accountId) => {
        const account = accounts.find((acc) => (acc.id || acc.value) === accountId);
        return account?.label || account?.account_name || 'Events';
      }),
    [trendChartData.accountIds, accounts]
  );

  // Cloud Filters Hook
  const {
    serviceNamesFilter,
    eventNamesFilter,
    isOptionsLoading: cloudOptionsLoading,
  } = useEventCloudFilter(
    selectedAccountId[0] ?? '',
    { subjectNamespace: selectedServiceName },
    { startTime: new Date(selectedDateRange.startDate).toISOString(), endTime: new Date(selectedDateRange.endDate).toISOString() }
  );

  const areFiltersDisabled = isTroubleshootPage && !selectedAccountId.length;

  // --- Effects ---

  // Intentionally depends only on sourceFilter (not router?.query?.source).
  // Purpose: initialize selectedSource once from the URL query when filter options first load.
  // Omitting router?.query?.source from deps prevents a re-run loop:
  // onSourceFilterChange → applyFiltersOnRouter updates the query → useEffect would fire again
  // even though state is already correct. After initialization, the handler owns the state.
  useEffect(() => {
    const fromQuery = syncFilterFromQuery(sourceFilter, router?.query?.source, (f) => f.value);
    if (fromQuery.length > 0) {
      setSelectedSource(fromQuery);
      return;
    }
    if (Array.isArray(persisted?.source) && persisted.source.length > 0) {
      setSelectedSource((prev) => {
        const next = syncFilterFromQuery(sourceFilter, persisted.source.join(','), (f) => f.value);
        if (prev.length === next.length && prev.every((item, i) => item?.value === next[i]?.value)) return prev;
        return next;
      });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sourceFilter]);

  // NB_STATUS_FILTER is a stable module-level constant so this runs once on mount,
  // reading the router query at that point to initialize. Same pattern as selectedSource.
  useEffect(() => {
    const fromQuery = syncFilterFromQuery(NB_STATUS_FILTER, router?.query?.nbStatus, (f) => f.value);
    if (fromQuery.length > 0) {
      setSelectedNbStatus(fromQuery);
      return;
    }
    if (Array.isArray(persisted?.nbStatus) && persisted.nbStatus.length > 0) {
      setSelectedNbStatus((prev) => {
        const next = syncFilterFromQuery(NB_STATUS_FILTER, persisted.nbStatus.join(','), (f) => f.value);
        if (prev.length === next.length && prev.every((item, i) => item?.value === next[i]?.value)) return prev;
        return next;
      });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    // Only sync from an explicit external source (prop or URL). If neither is
    // set, leave selectedAccountId as-is — it may have come from persisted
    // storage on mount, and there's nothing here to override it with.
    const raw = accountId || router.query.accountIds;
    if (!raw) return;
    const next = String(raw).split(',').filter(Boolean);
    setSelectedAccountId((prev) => {
      if (prev.length === next.length && prev.every((id, i) => id === next[i])) return prev;
      return next;
    });
  }, [accountId, router.query.accountIds]);

  // Follow start_time/end_time when something OUTSIDE this table changes them —
  // on Troubleshoot the briefing strip above owns a range picker of its own, and
  // getInitialTime() only reads the URL at mount, so without this the briefing
  // and the list silently drift onto different windows. Same shape as the
  // accountIds sync above; the identity guard is what keeps it from looping when
  // handleDateRangeChange is the one that wrote the URL. Troubleshoot-only: the
  // other pages mounting this table have no second control over the range, and
  // several carry start_time/end_time from the global filter.
  useEffect(() => {
    if (!isTroubleshootPage) return;
    const startTime = Number(getValidParam(router.query.start_time));
    const endTime = Number(getValidParam(router.query.end_time));
    if (!Number.isFinite(startTime) || !Number.isFinite(endTime) || endTime <= startTime) return;
    setSelectedDateRange((prev) => {
      if (prev?.startDate === startTime && prev?.endDate === endTime) return prev;
      // shortcutClickTime 0 = a custom (absolute) range, which is what an
      // externally-set window is as far as this table's picker is concerned.
      return { startDate: startTime, endDate: endTime, shortcutClickTime: 0 };
    });
    setCurrentPage(0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isTroubleshootPage, router.query.start_time, router.query.end_time]);

  // Once the real accounts list has loaded, drop any cached/URL account ids
  // that no longer exist (deleted account, revoked access). Without this,
  // a stale id never shows as a selected chip (the dropdown only renders
  // selections found in `accounts`) yet keeps being sent on every API call.
  useEffect(() => {
    if (!accounts.length || !selectedAccountId.length) return;
    const validIds = new Set(accounts.map((acc) => acc.id || acc.value));
    const pruned = selectedAccountId.filter((id) => validIds.has(id));
    if (pruned.length === selectedAccountId.length) return;
    setSelectedAccountId(pruned);
    applyFiltersOnRouter(router, { accountIds: pruned.join(',') });
    writePersistedFilters(persistKey, { accountId: pruned });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accounts, selectedAccountId]);

  useEffect(() => {
    if (isTroubleshootPage) {
      setTableColumns(troubleshootColumns);
    } else {
      setTableColumns(resolvedInitialColumns);
    }
  }, [isTroubleshootPage, resolvedInitialColumns, troubleshootColumns]);

  const currentHeader = useMemo(() => {
    return tableColumns.map((item) => {
      if (item?.name) {
        return {
          name: item.name,
          sortEnabled: item?.sortEnabled,
          width: item?.width,
          exportEnabled: item?.exportEnabled ?? true,
          info: item?.info,
          infoPlacement: item?.infoPlacement,
          component: item?.component,
          // `truncate` and `align` have to survive this remap: they're what makes the
          // table clamp a cell to its own column. Dropping them let a long alert title
          // render at full width and paint over the Triage Score column beside it.
          ...(item?.truncate && { truncate: item.truncate }),
          ...(item?.align && { align: item.align }),
          ...(item?.size && { size: item.size }),
          ...(item?.minWidth !== undefined && { minWidth: item.minWidth }),
          ...(item?.maxWidth !== undefined && { maxWidth: item.maxWidth }),
          ...(item?.mandatory && { mandatory: item.mandatory }),
          ...(item?.defaultVisible !== undefined && { defaultVisible: item.defaultVisible }),
        };
      }
      return { name: item, sortEnabled: false, width: '10%' };
    });
  }, [tableColumns]);

  const rawEventsRef = useRef([]);
  const ticketReferenceMapRef = useRef(new Map());
  // event id -> the display name of whoever manually closed it, prefetched in
  // listEvents' non-blocking second pass for the current page's Closed rows.
  const closedByMapRef = useRef(new Map());
  const buildRowDataRef = useRef(null);
  // Sequence guards so a slow, superseded request can't overwrite state set by a
  // later, faster one (e.g. rapid filter changes firing overlapping API calls).
  const eventsRequestIdRef = useRef(0);
  const trendRequestIdRef = useRef(0);

  // Mirror the parent's defaultQuery.aggregation_key into the filter state while
  // rendering (React applies the update before running effects) rather than in
  // an effect. listEvents() overwrites the query key with selectedAggregationKey,
  // so if this sync landed a commit later — as an effect would — the fetch effect
  // below would fire once with the previous tab's key. Adjusting state during
  // render keeps them in the same commit. See react.dev "You Might Not Need an
  // Effect" → adjusting state when a prop changes.
  const aggKeyJson = JSON.stringify(defaultQuery?.aggregation_key);
  const [prevAggKeyJson, setPrevAggKeyJson] = useState(aggKeyJson);
  if (aggKeyJson !== prevAggKeyJson) {
    setPrevAggKeyJson(aggKeyJson);
    const next = defaultQuery?.aggregation_key;
    const nextState = next
      ? (Array.isArray(next) ? next : typeof next === 'string' ? next.split(',') : [next])
          .filter((v) => v != null && v !== '')
          .map((v) => ({ value: v }))
      : [];
    if (JSON.stringify(selectedAggregationKey) !== JSON.stringify(nextState)) {
      setSelectedAggregationKey(nextState);
    }
  }

  // Reset paging whenever the parent swaps the query (e.g. the Pod Errors
  // error-type toggle). Holding the old offset refetches page N of a different
  // result set, which usually renders an empty table under a paginator that
  // still reads page N.
  useEffect(() => {
    setCurrentPage(0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [JSON.stringify(defaultQuery)]);

  // --- Filter Handlers ---

  // Derive account type synchronously from the accounts list so isFilterVisible
  // is correct in the same render that accounts load — avoiding the race where
  // accountType state (set via setAccountType inside the hook) hasn't flushed yet
  // when the fetch effect fires due to accounts.length changing.
  const resolvedAccountType = useMemo(() => {
    if (!accounts?.length || !selectedAccountId?.length) return accountType;
    const id = Array.isArray(selectedAccountId) ? selectedAccountId[0] : selectedAccountId;
    const account = accounts.find((acc) => (acc.id || acc.value) === id);
    return account?.cloud_provider ?? accountType;
  }, [accounts, selectedAccountId, accountType]);

  const isK8sFilterVisible = resolvedAccountType === 'K8s' && (!isTroubleshootPage || selectedAccountId.length > 0);
  const isCloudFilterVisible = ['AWS', 'GCP', 'Azure'].includes(resolvedAccountType) && (!isTroubleshootPage || selectedAccountId.length > 0);
  // Event type (aggregation_key) applies to every account type, so on the
  // all-accounts Troubleshoot view it stays available even though the
  // K8s-only filters (namespace, workload, subject type) are hidden.
  const isEventTypeFilterVisible = isK8sFilterVisible || (isTroubleshootPage && selectedAccountId.length === 0);

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setRowsPerPage(limit);
  };

  const onAccountFilterChange = (_e, value) => {
    const ids = (value || []).map((v) => v.value);
    setSelectedAccountId(ids);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { accountIds: ids.join(',') });
    writePersistedFilters(persistKey, { accountId: ids });
  };

  const onNamespaceFilterChange = (e, _p) => {
    setSelectedNamespace(e?.target?.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventNamespace: e?.target?.value });
    writePersistedFilters(persistKey, { namespace: e?.target?.value });
  };

  const onWorkloadFilterChange = (e) => {
    setSelectedWorkload(e?.target.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventSubjectName: e?.target?.value });
    writePersistedFilters(persistKey, { workload: e?.target?.value });
  };

  const onTypeFilterChange = (e, _p) => {
    setSelectedSubjectType(e?.target?.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventSubjectType: e?.target?.value });
    writePersistedFilters(persistKey, { subjectType: e?.target?.value });
  };

  const onAggregationKeyFilterChange = (_e, _p) => {
    if (_p && _p.length > 0) {
      setSelectedAggregationKey(_p);
    } else {
      setSelectedAggregationKey([]);
    }
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventAggregationKey: _p?.map((v) => v.value) });
    writePersistedFilters(persistKey, { aggregationKey: _p?.map((v) => v.value) ?? [] });
  };

  const onPriorityFilterChange = (e, _p) => {
    setSelectedPriority(e?.target?.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventPriority: e?.target?.value });
    writePersistedFilters(persistKey, { priority: e?.target?.value });
  };

  const onNubiRankFilterChange = (e, _p) => {
    setSelectedNubiRank(e?.target?.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventComputedPriority: e?.target?.value });
    writePersistedFilters(persistKey, { computedPriority: e?.target?.value });
  };

  const onStatusFilterChange = (e, _p) => {
    setSelectedStatus(e?.target?.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { eventStatus: e?.target?.value });
    writePersistedFilters(persistKey, { status: e?.target?.value });
  };

  const onSourceFilterChange = (e, _p) => {
    const value = e?.target?.value ?? [];
    setSelectedSource(value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { source: value.map((s) => s.value).join(',') });
    writePersistedFilters(persistKey, { source: value.map((s) => s.value) });
  };

  const onNbStatusFilterChange = (e, _p) => {
    const value = e?.target?.value ?? [];
    setSelectedNbStatus(value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { nbStatus: value.map((v) => v.value).join(',') });
    writePersistedFilters(persistKey, { nbStatus: value.map((v) => v.value) });
  };

  const onSortByChange = (e, _p) => {
    setSelectedSortBy(e?.target?.value);
    setCurrentPage(0);
    applyFiltersOnRouter(router, { sortBy: e?.target?.value });
    writePersistedFilters(persistKey, { sortBy: e?.target?.value });
  };

  const onServiceNamesFilterChange = (e) => {
    setSelectedServiceName(e?.target?.value);
    setCurrentPage(0);
    writePersistedFilters(persistKey, { serviceName: e?.target?.value });
  };

  const onEventNamesFilterChange = (e) => {
    setSelectedEventName(e?.target?.value || '');
    setCurrentPage(0);
    writePersistedFilters(persistKey, { eventName: e?.target?.value || '' });
  };

  // --- Ticket & Menu Handlers ---

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const getTicketDescription = (data) => {
    let description = '';
    description += '**Title**: ' + data.title + '\n';
    description += '**Priority**: ' + data.priority + '\n';
    description += '**Aggregation Key**: ' + data.aggregation_key + '\n';
    description += '**Subject Type**: ' + data.subject_type + '\n';
    description += '**Subject Name**: ' + data.subject_name + '\n';
    description += '**Subject Namespace**: ' + data.subject_namespace + '\n';
    return description;
  };

  // Backend tickets_create authorizes read-only roles too — gate on read access,
  // not write (@lib/auth#canCreateTicket, #40211).
  const canCreateTicketFor = (item) => canCreateTicket(item?.account_id);

  const getMenuItems = (item, disableTicket) => {
    const ticketAllowed = canCreateTicketFor(item);
    // Close/Open lives on the Alert Status badge's own dropdown (AlertStatusBadge),
    // not here — matching how Triage Status exposes its transitions on the badge
    // rather than in this overflow menu.
    let MENU_ITEMS;
    if (hasWriteAccess(item.account_id)) {
      MENU_ITEMS = [
        {
          icon: TicketsIcon,
          // ThreeDotsMenu items can't show a hover tooltip when disabled, so name
          // the required grant inline (the user can tell an admin exactly what to
          // grant) rather than in a tooltip.
          label: ticketAllowed ? 'Create Ticket' : 'Create Ticket · requires account access',
          id: 'create-ticket',
          disabled: disableTicket || !ticketAllowed,
          iconBlack: true,
        },
        {
          reactIcon: <MdOutlineCategory color={ds.gray[600]} size={18} />,
          label: 'Classify',
          id: 'classify',
        },
        {
          icon: WorkflowIcon,
          label: 'Create Automation',
          id: 'create-automation',
          iconBlack: true,
        },
      ];
    } else {
      MENU_ITEMS = [
        {
          icon: TicketsIcon,
          // ThreeDotsMenu items can't show a hover tooltip when disabled, so name
          // the required grant inline (the user can tell an admin exactly what to
          // grant) rather than in a tooltip.
          label: ticketAllowed ? 'Create Ticket' : 'Create Ticket · requires account access',
          id: 'create-ticket',
          disabled: disableTicket || !ticketAllowed,
          iconBlack: true,
        },
      ];
    }
    return MENU_ITEMS;
  };

  const onMenuClick = (menuItem, data) => {
    if (menuItem.id === 'create-ticket') {
      setTicketData(data);
      setIsTicketCreateFormOpen(true);
    }
    if (menuItem.id === 'classify') {
      setSelectedEvent(data);
      setIsClassifyModalOpen(true);
    }
    if (menuItem.id === 'create-automation') {
      const accountId = data.account_id || router.query.accountId;
      const params = new URLSearchParams({ accountId, returnUrl: router.asPath });
      if (data.aggregation_key) params.set('eventType', data.aggregation_key);
      if (data.priority) params.set('eventPriority', data.priority);
      if (data.source) params.set('eventSource', data.source);
      if (accountId) params.set('eventCluster', accountId);
      if (data.subject_namespace) params.set('eventNamespace', data.subject_namespace);
      router.push(`/automation/new?${params.toString()}`);
    }
  };

  const handleToggleEventStatus = async (eventId, newStatus, details) => {
    try {
      await k8sApi.updateEventStatus(eventId, newStatus, details);
      rawEventsRef.current = rawEventsRef.current.map((e) => (e.id === eventId ? { ...e, status: newStatus } : e));
      if (newStatus === 'CLOSED') {
        const closerName = getUserSession()?.user?.name || getUserSession()?.user?.email;
        if (closerName) {
          closedByMapRef.current.set(eventId, {
            name: closerName,
            reasonCode: details?.reasonCode,
            reasonText: details?.reasonText,
            evidenceUrl: details?.evidenceUrl,
          });
        }
      } else {
        closedByMapRef.current.delete(eventId);
      }
      if (buildRowDataRef.current) {
        setData(buildRowDataRef.current(rawEventsRef.current, ticketReferenceMapRef.current));
      }
      snackbar.success(newStatus === 'CLOSED' ? 'Event closed' : 'Event opened');
    } catch (_error) {
      snackbar.error(newStatus === 'CLOSED' ? 'Failed to close event' : 'Failed to open event');
    }
  };

  const handleTicketSuccess = ({ ticketId, url } = {}) => {
    const fingerprint = ticketData?.fingerprint;
    if (!fingerprint || !buildRowDataRef.current) return;
    ticketReferenceMapRef.current.set(fingerprint, { ticket_id: ticketId, url });
    setData((prev) => {
      const next = [...prev];
      rawEventsRef.current.forEach((e, idx) => {
        if (e.fingerprint === fingerprint) {
          next[idx] = buildRowDataRef.current([rawEventsRef.current[idx]], ticketReferenceMapRef.current)[0];
        }
      });
      return next;
    });
  };

  const handlePriorityChange = (eventId, newPriority, newScore, newFactors) => {
    rawEventsRef.current = rawEventsRef.current.map((e) =>
      e.id === eventId
        ? {
            ...e,
            computed_priority: newPriority,
            ...(newScore !== undefined ? { computed_score: newScore } : {}),
            ...(newFactors !== undefined ? { score_factors: newFactors } : {}),
          }
        : e
    );
    if (buildRowDataRef.current) {
      setData(buildRowDataRef.current(rawEventsRef.current, ticketReferenceMapRef.current));
    }
  };

  const handleTicketFailure = (res) => {
    snackbar.error(`Failed! ${res}`);
  };

  const handleDateRangeChange = (passedSelectedDateTime) => {
    setCurrentPage(0);
    const next = {
      startDate: passedSelectedDateTime.startTime,
      endDate: passedSelectedDateTime.endTime,
      shortcutClickTime: passedSelectedDateTime.shortcutClickTime ?? 0,
    };
    setSelectedDateRange(next);
    // A filter-less table is embedded (row drill-down): its picker scopes only
    // its own list. start_time/end_time in the URL are the page's scope — the
    // Troubleshoot sub-tab remount key and the briefing both follow them.
    if (!enableFilters) return;
    applyFiltersOnRouter(router, {
      start_time: passedSelectedDateTime.startTime,
      end_time: passedSelectedDateTime.endTime,
      time_shortcut: isTroubleshootPage ? undefined : next.shortcutClickTime || undefined,
    });
    // Persist the shortcut duration when known so we can rehydrate as a relative
    // range. For a custom range (shortcutClickTime = 0) persist the absolute
    // bounds; getInitialTime() ignores them once they're > 30 days old.
    writePersistedFilters(persistKey, {
      shortcutClickTime: next.shortcutClickTime,
      startDate: next.startDate,
      endDate: next.endDate,
    });
  };

  const handleClearFilters = () => {
    setSearchByLabel('');
    setAppliedSearchByLabel('');
    setCurrentPage(0);
  };

  // --- Data Fetching ---

  const listEvents = () => {
    if (!selectedAccountId.length && !isTroubleshootPage) {
      return;
    }
    const uniqueView = viewMode === 'unique' && isTroubleshootPage;
    const requestId = ++eventsRequestIdRef.current;
    setData([]);
    setTotalCount(0);
    let query = {
      exact_subject_name_search: getValidParam(router.query?.exact) === 'true',
    };

    if (selectedAccountId.length) {
      query.account_id = selectedAccountId;
    }

    if (defaultQuery) {
      query = { ...query, ...defaultQuery };
    }
    if (isK8sFilterVisible) {
      // Clearing a filter must drop the key from the query (#34105) — but only for keys
      // that the filter state actually owns. defaultQuery is mirrored into that state
      // under camelCase aliases only (namespace / workloadName / subjectName /
      // aggregation_key), so a caller passing the raw snake_case subject_name /
      // subject_namespace scope (Pod Details, drill-down tables) left the selections
      // empty and had its scope deleted here — showing every account event instead.
      const scopedByCaller = (key) => {
        const scope = defaultQuery?.[key];
        return Array.isArray(scope) ? scope.length > 0 : Boolean(scope);
      };
      if (selectedNamespace) {
        query.subject_namespace = selectedNamespace;
      } else if (!scopedByCaller('subject_namespace')) {
        delete query.subject_namespace;
      }
      if (selectedWorkload) {
        query.subject_name = selectedWorkload;
      } else if (!scopedByCaller('subject_name')) {
        delete query.subject_name;
      }
    }
    if (isEventTypeFilterVisible) {
      if (selectedAggregationKey?.length > 0) {
        query.aggregation_key = selectedAggregationKey.map((f) => f.value || f);
      } else {
        delete query.aggregation_key;
      }
    }
    if (selectedSubjectType && isK8sFilterVisible) {
      query.subject_type = selectedSubjectType;
    }
    if (selectedPriority) {
      query.priority = selectedPriority;
    } else {
      delete query.priority;
    }
    if (selectedNubiRank) {
      query.computed_priority = selectedNubiRank;
    } else {
      delete query.computed_priority;
    }
    if (selectedStatus) {
      query.status = selectedStatus;
    } else {
      delete query.status;
    }
    if (selectedSource && selectedSource.length > 0) {
      query.source = selectedSource?.map((e) => e.value);
    }
    const effectiveRange = resolveEffectiveRange(selectedDateRange);
    if (defaultQuery.startDate) {
      query.startDate = new Date(defaultQuery.startDate);
    } else if (effectiveRange.startDate) {
      query.startDate = new Date(effectiveRange.startDate);
    }
    if (defaultQuery.endDate) {
      query.endDate = new Date(defaultQuery.endDate);
    } else if (effectiveRange.endDate) {
      query.endDate = new Date(effectiveRange.endDate);
    }
    if (resource_ids.length) {
      query.resource_ids = resource_ids;
    }
    if (appliedSearchByLabel) {
      query.labelFilter = appliedSearchByLabel;
    } else if (defaultQuery?.searchByLabel) {
      // Support searchByLabel from defaultQuery (e.g., from drilldown queries)
      query.searchByLabel = defaultQuery.searchByLabel;
    }
    if (appliedSearchByMessage) {
      query.messageSearch = appliedSearchByMessage;
    }
    if (isCloudFilterVisible) {
      if (selectedServiceName) {
        query.subject_namespace = selectedServiceName;
      }
      if (selectedEventName) {
        query.aggregation_key = selectedEventName;
      }
    }
    if (selectedNbStatus && selectedNbStatus.length > 0) {
      query.nb_status = selectedNbStatus.map((s) => s?.value || s);
    }
    if (selectedSortBy) {
      query.sort_by = selectedSortBy;
      query.sort_order = 'desc';
    }
    if (selectedIssueType === 'new') {
      query.is_new_issue = true;
    } else if (selectedIssueType === 'recurring') {
      query.is_new_issue = false;
    }
    // Dashboard-only: hide low-signal config-change records from the Events list.
    if (isTroubleshootPage) {
      query.aggregation_key_nin = EXCLUDED_TRIAGE_AGGREGATION_KEYS;
    }
    // Same-subject incident grouping (#34655): members drill-down (children of
    // one leader) or the default list (children folded unless toggled visible).
    // Folding applies only to the TOP-LEVEL lists — embedded usages (row
    // drill-downs scoped by fingerprint, filter-less nested tables) must show
    // every event or a drill-down whose events are group children renders
    // empty.
    const embedded = !enableFilters || Boolean(defaultQuery?.fingerprint);
    if (incidentLeaderId) {
      // Group membership is absolute: drop every inherited filter (the page
      // URL leaks eventAggregationKey/priority/etc. into this component's
      // state, which would silently hide members that don't match the page's
      // current filter — leaving the "+7" chip disagreeing with a 3-row list).
      query = {
        incident_leader_id: incidentLeaderId,
        account_id: query.account_id,
        startDate: query.startDate,
        endDate: query.endDate,
        sort_by: 'starts_at',
        sort_order: 'asc',
      };
    } else if (!embedded && viewMode === 'grouped') {
      query.hide_incident_children = true;
    }
    setLoading(true);

    // Build row data from events + ticket map
    const buildRowData = (events, ticketReferenceMap) => {
      // Pre-compute header names as a Set for O(1) lookups instead of
      // rebuilding an array and calling .includes() per row.
      const headersSet = new Set(currentHeader.map((h) => h.name));
      // Pre-index accounts by id for O(1) lookup per row.
      const accountById = isTroubleshootPage ? new Map(accounts.map((acc) => [acc.id || acc.value, acc])) : null;

      return events?.map((item) => {
        const row = [];

        if (headersSet.has('Triage Score')) {
          row.push({
            component: (
              <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[1] }}>
                <TriageScore
                  score={item.computed_score}
                  priority={item.computed_priority}
                  scoreFactors={item.score_factors}
                  confidence={item.score_confidence}
                  eventId={item.id}
                  accountId={item.account_id}
                  canWrite={hasWriteAccess(item.account_id)}
                  onChanged={(newPriority, newScore, newFactors) => handlePriorityChange(item.id, newPriority, newScore, newFactors)}
                />
                <NotificationsPausedBadge scoreFactors={item.score_factors} size='compact' />
              </Box>
            ),
          });
        }
        if (headersSet.has('Source Severity')) {
          row.push({
            component: (
              <Box
                sx={{
                  display: 'flex',
                  flexDirection: 'column',
                  alignItems: 'center',
                  gap: 0,
                  '@media(max-width: 1100px)': {
                    '& p': {
                      fontSize: ds.text.bodyLg,
                    },
                  },
                }}
              >
                <SeverityIcon level={toSeverityLevel(item.priority)} aria-label={`${item.priority || 'unknown'}`} />
                <Datetime value={item.created_at || item.starts_at} sx={{ fontSize: ds.text.caption }} />
              </Box>
            ),
            data: item.priority,
          });
        }

        if (headersSet.has('Application')) {
          const account = accountById?.get(item.account_id) ?? null;
          const cloudProvider = account?.cloud_provider || resolvedAccountType;
          const namespaceLabel = cloudProvider && cloudProvider !== 'K8s' ? 'svc' : 'ns';
          row.push({
            component: (
              <Box
                sx={{
                  '@media(max-width: 1100px)': {
                    '& p': {
                      fontSize: ds.text.bodyLg,
                    },
                  },
                }}
              >
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  <Text showAutoEllipsis value={item.subject_name} />
                  {item.is_new_issue && (
                    <Tooltip
                      title={`First seen: ${
                        item.fingerprint_first_seen_at ? new Date(item.fingerprint_first_seen_at).toLocaleString() : 'within 7 days'
                      }`}
                    >
                      <span>
                        <Chip variant='tag' tone='success' size='xs' data-testid='new-issue-chip'>
                          NEW
                        </Chip>
                      </span>
                    </Tooltip>
                  )}
                  <RecordOnlyChip event={item} />
                  {item.incident_member_count > 0 && (
                    <Tooltip
                      title={`${item.incident_member_count} related alert${
                        item.incident_member_count > 1 ? 's' : ''
                      } on this subject grouped under this event`}
                    >
                      <span>
                        <Chip variant='tag' tone='warning' size='xs' data-testid='incident-leader-chip'>
                          +{item.incident_member_count} GROUPED
                        </Chip>
                      </span>
                    </Tooltip>
                  )}
                  {item.incident_leader_id && (
                    <Tooltip title='Part of an alert group on this subject — click to open the leading event'>
                      <span
                        style={{ cursor: 'pointer' }}
                        onClick={(e) => {
                          e.stopPropagation();
                          window.open(`/investigate?id=${item.incident_leader_id}&accountId=${item.account_id}`, '_blank');
                        }}
                      >
                        <Chip variant='tag' tone='neutral' size='xs' data-testid='incident-child-chip'>
                          GROUPED
                        </Chip>
                      </span>
                    </Tooltip>
                  )}
                </Box>
                {isTroubleshootPage && account && (
                  <Text value={`acc: ${account?.label || account?.account_name || item.account_id}`} secondaryText showAutoEllipsis />
                )}
                {item.subject_owner && <Text value={`workload: ${item.subject_owner}`} secondaryText showAutoEllipsis />}
                {item.subject_namespace && <Text value={`${namespaceLabel}: ${item.subject_namespace}`} secondaryText showAutoEllipsis />}
              </Box>
            ),
          });
        }
        if (headersSet.has('Message') || headersSet.has('Title')) {
          row.push({
            component: ClusterNameWithRegion({
              name: item.title,
              hideIcon: true,
              // No `smallScreenWidth`: the Message column is already percentage-sized by the
              // table, so pinning it to a fixed 120px under 1100px only squeezed the copy into
              // a sliver while the cell around it stayed wide.
              maxWidth: '100%',
              showAutoEllipsis: true,
              lineClamp: 3,
              showTooltip: false,
              cursorPointer: false,
              wordBreak: true,
              font: ds.text.small,
              sx: {
                fontStyle: 'italic',
              },
              region: (
                <>
                  {ticketReferenceMap.has(item.fingerprint) && (
                    <TicketLink
                      ticketURL={ticketReferenceMap.get(item.fingerprint)?.url}
                      ticketID={ticketReferenceMap.get(item.fingerprint)?.ticket_id}
                    />
                  )}
                  {item.pr_url && <PRLink prURL={item.pr_url} />}
                </>
              ),
            }),
            drilldownQuery: { workloadName: item.workload_name, namespaceName: item.namespace_name, id: item.id },
            data: item.title,
          });
        }
        if (headersSet.has('Event Type')) {
          row.push({
            component: <Text showAutoEllipsis value={titleCaseForAggregationKey(item.aggregation_key)} />,
            data: item.aggregation_key,
          });
        }
        if (headersSet.has('Alert Status')) {
          row.push({
            component: (
              <Box
                sx={{
                  display: 'flex',
                  flexDirection: 'column',
                  alignItems: 'center',
                }}
              >
                <AlertStatusBadge
                  eventId={item.id}
                  status={item.status}
                  canToggle={hasWriteAccess(item.account_id)}
                  closedByName={closedByMapRef.current.get(item.id)?.name}
                  closedReasonCode={closedByMapRef.current.get(item.id)?.reasonCode}
                  closedReasonText={closedByMapRef.current.get(item.id)?.reasonText}
                  closedEvidenceUrl={closedByMapRef.current.get(item.id)?.evidenceUrl}
                  onToggle={handleToggleEventStatus}
                />
              </Box>
            ),
          });
        }
        if (headersSet.has('Error Type')) {
          const alertData = safeJSONParse(item.labels) || '{}';
          if (alertData && Object.keys(alertData).length > 0) {
            const navigateUrl = !router.pathname.includes('/kubernetes/details')
              ? `kubernetes/details/${item.account_id}?name=${item.aggregation_key}#monitoring/alert-manager`
              : `${item.account_id}?name=${item.aggregation_key}#monitoring/alert-manager`;
            row.push({
              text: (
                <Box
                  sx={{
                    minWidth: showEllipsis && ds.space.mul(0, 75),
                    '@media(max-width: 1100px)': {
                      '& p': {
                        fontSize: ds.text.bodyLg,
                      },
                    },
                  }}
                >
                  <Link style={{ textDecoration: 'none', display: 'inline-flex' }} target={'_blank'} href={navigateUrl} openInNew={true}>
                    <Text showAutoEllipsis value={titleCaseForAggregationKey(item.aggregation_key)} />
                  </Link>
                </Box>
              ),
            });
          } else {
            row.push({
              text: (
                <Box
                  sx={{
                    minWidth: showEllipsis && ds.space.mul(0, 75),
                    '@media(max-width: 1100px)': {
                      '& p': {
                        fontSize: ds.text.bodyLg,
                      },
                    },
                  }}
                >
                  <Text showAutoEllipsis value={titleCaseForAggregationKey(item.aggregation_key)} />
                </Box>
              ),
            });
          }
        }
        if (headersSet.has('Source')) {
          row.push({
            text: <Text showAutoEllipsis value={titleCaseForAggregationKey(item.source || '')} />,
            data: item.source,
          });
        }
        if (headersSet.has('Triage Status')) {
          row.push({
            component: (
              <NBStatusBadge
                eventId={item.id}
                currentStatus={item.nb_status || 'OPEN'}
                snoozedUntil={item.snoozed_until}
                onStatusChange={(newStatus, snoozedUntil) => {
                  rawEventsRef.current = rawEventsRef.current.map((e) =>
                    e.id === item.id ? { ...e, nb_status: newStatus, snoozed_until: snoozedUntil ?? null } : e
                  );
                  if (buildRowDataRef.current) {
                    setData(buildRowDataRef.current(rawEventsRef.current, ticketReferenceMapRef.current));
                  }
                }}
                onCreateTicket={
                  canCreateTicketFor(item) && !ticketReferenceMap.has(item.fingerprint || item.id)
                    ? () => {
                        setTicketData(item);
                        setIsTicketCreateFormOpen(true);
                      }
                    : undefined
                }
                disabled={!hasWriteAccess(item.account_id)}
                disableSnoozeTooltip
                tooltipTitle={getTriageStatusTooltip(item.nb_status || 'OPEN', item.snoozed_until)}
              />
            ),
            data: item.nb_status || 'OPEN',
          });
        }
        row.push({
          component: item.aggregation_key && (
            <Box display={'flex'} flexDirection={'row'} alignItems={'center'} gap={ds.space[2]} justifyContent={'center'}>
              <DsButton
                tone='secondary'
                size='xs'
                trailingAccent={<FiArrowRight />}
                href={`/investigate?id=${item.id}&accountId=${item.account_id}`}
                data-testid={item.is_investigated ? 'view-analysis-btn' : 'investigate-btn'}
              >
                {item.is_investigated ? 'View Analysis' : 'Investigate'}
              </DsButton>
              <ThreeDotsMenu
                sx={{ ...action.primary }}
                menuItems={getMenuItems(item, ticketReferenceMap.has(item.fingerprint))}
                data={item}
                onMenuClick={onMenuClick}
              />
            </Box>
          ),
          exportEnabled: false,
        });
        return row;
      });
    };

    buildRowDataRef.current = buildRowData;

    // Fire data query (onlyData skips count) and count query in parallel. In
    // 'unique' view both come from one fingerprint-level grouping request: rows
    // grouped by fingerprint, count = COUNT(DISTINCT fingerprint).
    let dataPromise;
    let countPromise;
    if (uniqueView) {
      const uniqueQuery = {
        account_id: query.account_id,
        start_date: query.startDate,
        end_date: query.endDate,
        aggregation_key: query.aggregation_key,
        aggregation_key_nin: query.aggregation_key_nin,
        subject_namespace: query.subject_namespace,
        subject_name: query.subject_name,
        subject_type: query.subject_type,
        status: query.status,
        // A row here is an issue, and its severity and rank are those of its
        // newest event: what the row shows and what the briefing counts. Both
        // filters match that one value (getK8sEventGroupings sends them as a
        // having), so each issue is in exactly one severity and one rank, and a
        // briefing tile opens a list of the size it showed.
        latest_priority: query.priority,
        nb_priority: query.computed_priority,
        source: query.source,
        nb_status: query.nb_status,
        is_new_issue: query.is_new_issue,
        search: query.messageSearch,
      };
      const groupingsPromise = k8sApi.getK8sEventGroupings(rowsPerPage, currentPage * rowsPerPage, uniqueQuery, UNIQUE_GROUP_BY, UNIQUE_COLS, {
        name: UNIQUE_SORT_MAP[selectedSortBy] || 'max_created_at',
        order: 'desc',
      });
      dataPromise = groupingsPromise.then((res) => ({
        data: { events: (res?.data?.event_groupings || []).map(mapUniqueRowToEvent) },
      }));
      countPromise = groupingsPromise.then((res) => ({ count: res?.data?.event_groupings_aggregate?.aggregate?.count ?? 0 }));
    } else {
      const dataQuery = { ...query, onlyData: true };
      dataPromise = k8sApi.getK8sEvents(rowsPerPage, currentPage * rowsPerPage, dataQuery);
      countPromise = k8sApi.getK8sEventsCount(query);
    }

    // Render rows as soon as events arrive; ticket badges are a non-blocking second pass.
    const dataAndTicketsPromise = dataPromise.then((res) => {
      if (requestId !== eventsRequestIdRef.current) return;
      const events = res.data?.events || [];
      rawEventsRef.current = events;
      ticketReferenceMapRef.current = new Map();
      closedByMapRef.current = new Map();
      setData(buildRowData(events, ticketReferenceMapRef.current));
      setLoading(false);

      const uniqueReferenceIds = new Set();
      events.forEach((item) => {
        if (item.fingerprint) uniqueReferenceIds.add(item.fingerprint);
      });
      const references = Array.from(uniqueReferenceIds);

      // "Closed by" tooltip / reopen-dropdown data for the current page's Closed
      // rows — batched in one call and independent of the tickets pass below, so
      // neither hovering nor opening the badge ever waits on a request (see
      // AlertStatusBadge).
      const closedEventIds = events.filter((item) => item.status === 'CLOSED').map((item) => item.id);
      if (closedEventIds.length) {
        k8sApi
          .getEventStatusChanges(closedEventIds)
          .then((changes) => {
            if (requestId !== eventsRequestIdRef.current) return;
            const closedByMap = new Map();
            (changes || []).forEach((change) => {
              if (change.event_id && change.changed_by_name) {
                closedByMap.set(change.event_id, {
                  name: change.changed_by_name,
                  reasonCode: change.reason_code,
                  reasonText: change.reason_text,
                  evidenceUrl: change.evidence_url,
                });
              }
            });
            closedByMapRef.current = closedByMap;
            setData(buildRowData(events, ticketReferenceMapRef.current));
          })
          .catch(() => {
            // Non-critical: the tooltip just falls back to plain "Closed".
          });
      }

      return ticketsApi.listTicketsSummary({ reference_id: references }).then((ticketRes) => {
        if (requestId !== eventsRequestIdRef.current) return;
        const ticketReferenceMap = new Map();
        ticketRes?.data?.tickets?.forEach((element) => {
          ticketReferenceMap.set(element.reference_id, element);
        });
        ticketReferenceMapRef.current = ticketReferenceMap;
        setData(buildRowData(events, ticketReferenceMap));
      });
    });

    // Count updates independently (doesn't block table rendering)
    countPromise.then((countRes) => {
      if (requestId !== eventsRequestIdRef.current) return;
      setTotalCount(countRes.count);
    });

    // Handle errors from the data chain
    dataAndTicketsPromise.catch(() => {
      if (requestId !== eventsRequestIdRef.current) return;
      setLoading(false);
    });
  };

  useEffect(() => {
    listEvents();
  }, [
    selectedAccountId,
    currentPage,
    rowsPerPage,
    selectedNamespace,
    selectedWorkload,
    selectedSubjectType,
    selectedAggregationKey,
    selectedPriority,
    selectedNubiRank,
    selectedDateRange,
    selectedStatus,
    JSON.stringify(defaultQuery),
    JSON.stringify(resource_ids),
    selectedSource,
    isTroubleshootPage,
    accounts.length,
    selectedServiceName,
    selectedEventName,
    selectedNbStatus,
    selectedSortBy,
    selectedIssueType,
    viewMode,
    incidentLeaderId,
    appliedSearchByLabel,
    appliedSearchByMessage,
  ]);

  useEffect(() => {
    if (!selectedAccountId.length && !isTroubleshootPage) {
      return;
    }
    if (!showTrendChart) {
      return;
    }
    let query = {
      priority: selectedPriority,
      start_date: selectedDateRange.startDate,
      end_date: selectedDateRange.endDate,
      status: selectedStatus,
    };

    if (selectedAccountId.length) {
      query.account_id = selectedAccountId;
    }

    if (isK8sFilterVisible) {
      if (selectedNamespace) query.subject_namespace = selectedNamespace;
      if (selectedSubjectType) query.subject_type = selectedSubjectType;
      if (selectedWorkload) query.subject_name = selectedWorkload;
    }

    if (isEventTypeFilterVisible && selectedAggregationKey?.length > 0) {
      query.aggregation_key = selectedAggregationKey.map((f) => f.value || f);
    }

    if (isCloudFilterVisible) {
      if (selectedServiceName) query.subject_namespace = selectedServiceName;
      if (selectedEventName) query.aggregation_key = selectedEventName;
    }

    if (selectedDateRange?.startDate) {
      query.start_date = new Date(selectedDateRange.startDate);
    }
    if (selectedDateRange?.endDate) {
      query.end_date = new Date(selectedDateRange.endDate);
    }
    if (resource_ids.length) {
      query.resource_ids = resource_ids;
    }
    if (isTroubleshootPage) {
      query.aggregation_key_nin = EXCLUDED_TRIAGE_AGGREGATION_KEYS;
    }
    if (defaultQuery) {
      query = { ...query, ...defaultQuery };
    }
    const requestId = ++trendRequestIdRef.current;
    setIsTrendChartLoading(true);
    k8sApi
      .getK8sEventGroupings(1000, 0, query)
      .then((res) => {
        if (requestId !== trendRequestIdRef.current) return;
        const groupings = res?.data?.event_groupings || [];

        // Build a shared, time-sorted x-axis from every distinct bucket so each
        // account's series lines up on the same dates.
        const sortedBuckets = [...new Set(groupings.map((g) => g.created_at))].sort(
          (a, b) => new Date(a || 0).getTime() - new Date(b || 0).getTime()
        );
        const bucketIndex = new Map(sortedBuckets.map((ts, i) => [ts, i]));
        const labels = sortedBuckets.map((ts) => getDateString(ts));

        // One series per account, aligned to the shared x-axis (missing buckets -> 0).
        const seriesByAccount = new Map();
        groupings.forEach((item) => {
          if (!seriesByAccount.has(item.account_id)) {
            seriesByAccount.set(
              item.account_id,
              Array.from({ length: sortedBuckets.length }, () => 0)
            );
          }
          seriesByAccount.get(item.account_id)[bucketIndex.get(item.created_at)] = item.event_count;
        });

        // Keep the raw account id per series. Display names are resolved
        // reactively in trendChartLabels (useMemo) so the effect doesn't have
        // to depend on the accounts list — which would otherwise refetch the
        // groupings every time that list resolves.
        const data = [];
        const accountIds = [];
        const chartColors = [];
        seriesByAccount.forEach((series, accountId) => {
          accountIds.push(accountId);
          chartColors.push(TREND_SERIES_COLORS[data.length % TREND_SERIES_COLORS.length]);
          data.push(series);
        });

        setTrendChartData({
          data: data,
          labels: labels,
          accountIds: accountIds,
          chartColors: chartColors,
        });
      })
      .finally(() => {
        if (requestId !== trendRequestIdRef.current) return;
        setIsTrendChartLoading(false);
      });
  }, [
    selectedAccountId,
    selectedNamespace,
    selectedWorkload,
    selectedSubjectType,
    selectedAggregationKey,
    selectedPriority,
    selectedNubiRank,
    selectedStatus,
    selectedDateRange,
    showTrendChart,
    isTroubleshootPage,
    isK8sFilterVisible,
    isEventTypeFilterVisible,
    isCloudFilterVisible,
    selectedServiceName,
    selectedEventName,
  ]);

  return (
    <>
      {isClassifyModalOpen && (
        <EventClassifyModal
          open={isClassifyModalOpen}
          handleClose={() => {
            setIsClassifyModalOpen(false);
            setSelectedEvent({});
          }}
          event={{
            id: selectedEvent?.id,
            title: selectedEvent?.title,
            fingerprint: selectedEvent?.fingerprint,
            accountId: selectedEvent?.account_id || selectedAccountId[0],
          }}
          onSuccess={(update) => {
            setIsClassifyModalOpen(false);
            setSelectedEvent({});
            rawEventsRef.current = rawEventsRef.current.map((e) =>
              e.id === update.eventId
                ? {
                    ...e,
                    ...(update.newStatus != null ? { nb_status: update.newStatus } : {}),
                    ...(update.newPriority != null ? { computed_priority: update.newPriority } : {}),
                    ...(update.snoozedUntil != null ? { snoozed_until: update.snoozedUntil } : {}),
                  }
                : e
            );
            if (buildRowDataRef.current) {
              setData(buildRowDataRef.current(rawEventsRef.current, ticketReferenceMapRef.current));
            }
          }}
        />
      )}
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Investigate Event - ' + ticketData?.title,
          description: getTicketDescription(ticketData),
          accountId: ticketData?.account_id,
        }}
        ticketUrl={{ url: `/investigate?id=${ticketData?.id}&accountId=${ticketData?.account_id}` }}
        reference={{
          id: ticketData?.fingerprint,
          type: 'kubernetes',
        }}
      />
      <ListingLayout id='all-events'>
        <ListingLayout.Toolbar
          actions={
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
              {showTimeFilter && !hideScopeFilters && (
                <CustomDateTimeRangePicker
                  key={dateDisplayNonce}
                  passedSelectedDateTime={{
                    startTime: selectedDateRange.startDate,
                    endTime: selectedDateRange.endDate,
                    shortcutClickTime: isTroubleshootPage ? 0 : selectedDateRange.shortcutClickTime || 0,
                  }}
                  minDate={new Date(new Date().getFullYear(), new Date().getMonth() - 6, 1)}
                  onChange={({ selection }) => handleDateRangeChange(selection)}
                />
              )}
              {enableFilters && isTroubleshootPage && (
                <ToggleGroup
                  id='events-view-mode'
                  selection='single'
                  size='sm'
                  ariaLabel='Events view'
                  value={viewMode}
                  onChange={setViewMode}
                  options={VIEW_MODE_OPTIONS}
                />
              )}
              {enableFilters && !isTroubleshootPage && (
                <DsSwitch
                  id='showGroupedChildren'
                  label='Grouped'
                  size='sm'
                  checked={viewMode === 'grouped'}
                  onChange={(_e, checked) => setViewMode(checked ? 'grouped' : 'all')}
                />
              )}
              <DsSwitch id='showTrend' label='Show Trend' size='sm' checked={showTrendChart} onChange={(_e, checked) => setShowTrendChart(checked)} />
              <DsButton
                tone='secondary'
                size='sm'
                composition='icon-only'
                icon={<IosShareOutlinedIcon />}
                aria-label='Share'
                tooltip='Share (coming soon)'
                id='all-events-share'
                disabled
              />
              <DownloadButton id='all-events-download' size='sm' onClick={() => ({ tableId: kubernetesEventsTable, fileName: 'event.csv' })} />
              <RefreshButton
                id='all-events-refresh'
                onRefresh={() => {
                  setSelectedDateRange((prev) => ({ ...prev, ...resolveEffectiveRange(prev) }));
                  setDateDisplayNonce((n) => n + 1);
                }}
                loading={loading}
              />
            </Box>
          }
        >
          {enableFilters && (
            <>
              {!disabledFilters.includes('search_message') && (
                <SearchInput
                  id='filter-search-message'
                  label='Search by message'
                  value={searchByMessage}
                  onChange={(next) => {
                    // Clearing the field by hand (not via the X) should drop the applied filter.
                    if (searchByMessage.trim() !== '' && next.trim() === '') {
                      setAppliedSearchByMessage('');
                      applyFiltersOnRouter(router, { messageSearch: '' });
                      setCurrentPage(0);
                    }
                    setSearchByMessage(next);
                  }}
                  onEnterPress={() => {
                    setAppliedSearchByMessage(searchByMessage);
                    applyFiltersOnRouter(router, { messageSearch: searchByMessage || '' });
                    setCurrentPage(0);
                  }}
                  onClear={() => {
                    setSearchByMessage('');
                    setAppliedSearchByMessage('');
                    applyFiltersOnRouter(router, { messageSearch: '' });
                    setCurrentPage(0);
                  }}
                />
              )}
              {isTroubleshootPage && !hideScopeFilters && (
                <FilterDropdown
                  id='filter-account'
                  label='Account'
                  multiple
                  grouped
                  groupIcon={renderAccountGroupIcon}
                  selectionWithinGroup
                  options={accounts.map((acc) => ({
                    label: acc.label || acc.account_name,
                    value: acc.id || acc.value,
                    group: acc.cloud_provider || 'Other',
                  }))}
                  value={accounts
                    .filter((acc) => selectedAccountId.includes(acc.id || acc.value))
                    .map((acc) => ({
                      label: acc.label || acc.account_name,
                      value: acc.id || acc.value,
                      group: acc.cloud_provider || 'Other',
                    }))}
                  onSelect={onAccountFilterChange}
                />
              )}

              {!disabledFilters.includes('search_labels') && (
                // Cloud alerts carry their resource's tags as labels, so this
                // filter is for every account, not only Kubernetes (#41158).
                <SearchInput
                  id='filter-search-labels'
                  label='Filter by label or tag (key=value)'
                  value={searchByLabel}
                  onChange={(next) => {
                    setSearchByLabel((prev) => {
                      if (prev.trim() !== '' && next.trim() === '') {
                        setAppliedSearchByLabel('');
                        setCurrentPage(0);
                      }
                      return next;
                    });
                  }}
                  onEnterPress={() => {
                    const { invalid } = parseLabelFilter(searchByLabel);
                    if (invalid.length) {
                      snackbar.error(`Use key=value, e.g. application-name=Citrix. Could not read: ${invalid.join(', ')}`);
                    }
                    setAppliedSearchByLabel(searchByLabel);
                    setCurrentPage(0);
                  }}
                  onClear={() => {
                    handleClearFilters();
                  }}
                />
              )}
              {!disabledFilters.includes('search_labels') && (
                <ResourceTagFilter
                  idPrefix='filter-events'
                  accountIds={selectedAccountId}
                  accounts={accounts}
                  startDate={selectedDateRange.startDate}
                  endDate={selectedDateRange.endDate}
                  labelFilter={appliedSearchByLabel}
                  onChange={(text) => {
                    setSearchByLabel(text);
                    setAppliedSearchByLabel(text);
                    setCurrentPage(0);
                  }}
                />
              )}
              {isK8sFilterVisible ? (
                <>
                  {!disabledFilters.includes('namespace') && (
                    <FilterDropdown
                      id='filter-namespace'
                      label='Namespace'
                      options={ensureSelectedInOptions(namespaceFilter, selectedNamespace)}
                      value={selectedNamespace}
                      onSelect={onNamespaceFilterChange}
                      disabled={areFiltersDisabled}
                      isOptionsLoading={isOptionsLoading.namespace}
                    />
                  )}
                  {!disabledFilters.includes('workload') && (
                    <FilterDropdown
                      id='filter-workload'
                      label='Workload'
                      options={ensureSelectedInOptions(workloadFilter, selectedWorkload)}
                      value={selectedWorkload}
                      onSelect={onWorkloadFilterChange}
                      disabled={areFiltersDisabled}
                      isOptionsLoading={isOptionsLoading.workload}
                    />
                  )}
                  {!disabledFilters.includes('subjectType') && (
                    <FilterDropdown
                      id='filter-subject-type'
                      label='Subject Type'
                      options={ensureSelectedInOptions(subjectTypeFilter, selectedSubjectType)}
                      value={selectedSubjectType}
                      onSelect={onTypeFilterChange}
                      disabled={areFiltersDisabled}
                      isOptionsLoading={isOptionsLoading.subjectType}
                    />
                  )}
                </>
              ) : null}
              {isEventTypeFilterVisible && !disabledFilters.includes('aggregationKey') && (
                <FilterDropdown
                  id='filter-event-type'
                  label='Event Type'
                  multiple
                  options={ensureSelectedInOptions(aggregationKeyFilter, selectedAggregationKey)}
                  value={selectedAggregationKey}
                  onSelect={onAggregationKeyFilterChange}
                  isOptionsLoading={isOptionsLoading.aggregationKey}
                />
              )}

              {isCloudFilterVisible ? (
                <>
                  <FilterDropdown
                    id='filter-event-name'
                    label='Event Name'
                    options={ensureSelectedInOptions(eventNamesFilter, selectedEventName)}
                    value={selectedEventName}
                    onSelect={onEventNamesFilterChange}
                    isOptionsLoading={cloudOptionsLoading.aggregationKey}
                  />
                  <FilterDropdown
                    id='filter-service-name'
                    label='Service Name'
                    options={ensureSelectedInOptions(serviceNamesFilter, selectedServiceName)}
                    value={selectedServiceName}
                    onSelect={onServiceNamesFilterChange}
                    isOptionsLoading={cloudOptionsLoading.namespace}
                  />
                </>
              ) : null}

              {!disabledFilters.includes('priority') && (
                <FilterDropdown
                  id='filter-priority'
                  label='Source Severity'
                  options={priorityFilter}
                  value={selectedPriority}
                  onSelect={onPriorityFilterChange}
                />
              )}
              {/* Troubleshoot-only: this table mounts on 11 other pages, and the
                  briefing strip that drills down on Nubi's rank only exists here.
                  The state and query wiring stay unconditional so a briefing
                  drill-down URL still applies its filter wherever it lands. */}
              {isTroubleshootPage && !disabledFilters.includes('nubiRank') && (
                <FilterDropdown
                  id='filter-nubi-rank'
                  label='Triage Priority'
                  options={nubiRankFilter}
                  value={selectedNubiRank}
                  onSelect={onNubiRankFilterChange}
                />
              )}
              {!disabledFilters.includes('status') && (
                <FilterDropdown id='filter-status' label='Status' options={statusFilter} value={selectedStatus} onSelect={onStatusFilterChange} />
              )}
              {!disabledFilters.includes('source') && (
                <FilterDropdown
                  id='filter-source'
                  label='Source'
                  multiple
                  options={sourceFilter}
                  value={selectedSource}
                  onSelect={onSourceFilterChange}
                  isOptionsLoading={isOptionsLoading.source}
                />
              )}
              {!disabledFilters.includes('nbStatus') && (
                <FilterDropdown
                  id='filter-nb-status'
                  label='Triage Status'
                  multiple
                  options={NB_STATUS_FILTER}
                  value={selectedNbStatus}
                  onSelect={onNbStatusFilterChange}
                />
              )}
              {!disabledFilters.includes('sortBy') && (
                <FilterDropdown id='filter-sort-by' label='Sort By' options={sortByOptions} value={selectedSortBy} onSelect={onSortByChange} />
              )}
              <FilterDropdown
                id='filter-issue-type'
                label='Issue Type'
                options={[
                  { value: 'all', label: 'All Issues' },
                  { value: 'new', label: 'New Issues' },
                  { value: 'recurring', label: 'Recurring Issues' },
                ]}
                value={selectedIssueType}
                onSelect={(e) => {
                  setSelectedIssueType(e.target.value);
                  setCurrentPage(0);
                  applyFiltersOnRouter(router, { issueType: e.target.value === 'all' ? '' : e.target.value });
                }}
              />
            </>
          )}
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          {showTrendChart && (
            <Chart.Line
              data={trendChartData.data}
              labels={trendChartData.labels}
              chartLabel={trendChartLabels}
              colors={trendChartData.chartColors}
              loading={isTrendChartLoading}
            />
          )}
          <KubernetesTable
            id={kubernetesEventsTable}
            headers={currentHeader}
            data={data}
            sort={{
              name: 'Alert Status',
              order: 'desc',
            }}
            onSortChange={undefined}
            showExpandable={false}
            rowsPerPage={rowsPerPage}
            onPageChange={onPageChange}
            totalRows={totalCount}
            loading={loading}
            rounded={ds.radius.md}
            pageNumber={currentPage + 1}
            tableHeadingCenter={['Source Severity', 'NB Priority', 'Triage Score', 'Alert Status', 'Triage Status', 'Action']}
            stickyColumnIndex={stickyColumnIndex}
            resizableColumns
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

KubernetesEventsTable.propTypes = {
  accountId: PropTypes.string,
  incidentLeaderId: PropTypes.string,
  recordsPerPage: PropTypes.number,
  defaultQuery: PropTypes.object,
  enableFilters: PropTypes.bool,
  disabledFilters: PropTypes.arrayOf(PropTypes.string),
  enableTrendChart: PropTypes.bool,
  heading: PropTypes.string,
  showEventTypeColumn: PropTypes.bool,
  tableColumns: PropTypes.arrayOf(
    PropTypes.oneOfType([
      PropTypes.string,
      PropTypes.shape({
        name: PropTypes.string.isRequired,
        width: PropTypes.string,
        sortEnabled: PropTypes.bool,
      }),
    ])
  ),
  stickyColumnIndex: PropTypes.oneOfType([PropTypes.string, PropTypes.number]),
  resource_ids: PropTypes.arrayOf(PropTypes.string),
  showTimeFilter: PropTypes.bool,
  hideScopeFilters: PropTypes.bool,
  isTroubleshootPage: PropTypes.bool,
};

export default KubernetesEventsTable;
