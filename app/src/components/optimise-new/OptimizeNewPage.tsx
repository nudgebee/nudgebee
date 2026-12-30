import { Box, Typography } from '@mui/material';
import { useEffect, useState, useCallback, useRef, useMemo } from 'react';
import { buildNubiOptimizePrompt } from 'src/utils/nubiPromptBuilder';
import { useNubiGlobalChat } from '@context/NubiGlobalChatContext';
import { useRouter } from 'next/router';
import { ds } from 'src/utils/colors';
import { useData } from '@context/DataContext';
import apiHome from '@api1/home';
import { transformClusters } from '@shared/layout/UpdateDataContext';
import recommendationApi from '@api1/recommendation';
import ticketsApi from '@api1/tickets';
import { toast as snackbar } from '@ui/Toast';
import { SeverityIcon, type SeverityLevel as DsSeverityLevel } from '@ui/SeverityIcon';
import { Skeleton } from '@ui/Skeleton';
import CustomTable from '@shared/tables/CustomTable';
import { DropdownMenu } from '@ui/DropdownMenu';
import CloseIcon from '@mui/icons-material/Close';
import KeyboardArrowDownIcon from '@mui/icons-material/KeyboardArrowDown';
import { useTenantBranding } from '@hooks/useTenantBranding';
import Currency from '@shared/format/Currency';
import Datetime from '@shared/format/Datetime';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import CopyButton from '@shared/buttons/CopyButton';
import Tooltip, { TooltipBody, OverflowTooltip } from '@ui/Tooltip';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import DismissModal from './DismissModal';
import TicketLink from '@shared/links/TicketLink';
import { formatMemory } from '@lib/formatter';
import ResolveModal from './ResolveModal';
import K8sActionModal from './K8sActionModal';
import SpotActionModal from './SpotActionModal';
import { isSpotRecommendation } from './spotActions';
import CloudActionModal from './CloudActionModal';
import { cloudActionFor } from './cloudActions';
import { k8sActionFor } from './k8sActions';
import CliCommandModal from './CliCommandModal';
import { Card } from '@ui/Card';
import { ListingLayout } from '@ui/ListingLayout';
import { Stat } from '@ui/Stat';
import { CostCallout } from '@ui/CostCallout';
import { Chip } from '@ui/Chip';
import { presentBand, presentRecommendation, presentBandOnly, safetyDotColor, type SafetyPresentation } from './safetyBand';
import SearchInput from '@ui/SearchInput';
import FilterDropdown from '@ui/FilterDropdown';
import { Button } from '@ui/Button';
import FileDownloadOutlinedIcon from '@mui/icons-material/FileDownloadOutlined';
import RecommendationDetailPanel from './RecommendationDetailPanel';
import ConfigRuleRollup from './ConfigRuleRollup';
import RowActions from './RowActions';
import { useFixesInProgress } from './fixInProgress';
import { type SeverityLevel } from './SeverityBadge';
import { splitSavings } from './rightSizingData';
import {
  RECOMMENDATION_CATEGORIES,
  UPGRADE_PLANNER_RULES,
  DEFAULT_STATUS,
  CATEGORY_LABELS,
  SAVINGS_BUCKETS,
  LAST_SEEN_BUCKETS,
  savingsBucketToParams,
  lastSeenBucketToParams,
  formatRuleName,
  ruleNameSearchText,
  makeRuleFilterValue,
  parseRuleFilterValue,
  parseQueryArray,
  accountFilterFromQuery,
  filtersToUrlQuery,
  getRecommendationBrief,
  getResourceDisplayName,
  safeParseJSON,
  STATUS_FILTER_OPTIONS,
  dismissalLabel,
  cardTabSx,
  type SortField,
  type SortDirection,
  isUnestimatedNativeCostFinding,
} from './utils';

// Inlined from the deleted SeveritySummaryBar — only the row shape, the
// component itself is replaced by the DS-Chip strip rendered in this file.
interface SeveritySummaryData {
  severity: SeverityLevel;
  count: number;
  savings: number;
}

interface FilterState {
  severity: SeverityLevel[];
  account: string[];
  // Single-select in the UI (the category stat-cards act as tabs), but kept as
  // an array so existing ?category= URLs with multiple values keep working.
  category: string[];
  search: string;
  safety: string[];
  rules: string[];
  // Empty = the default working view (DEFAULT_STATUS); an explicit selection can
  // surface Dismissed/snoozed rows, which the default deliberately hides.
  status: string[];
  savings: string;
  lastSeen: string;
}

const SEVERITY_ORDER: SeverityLevel[] = ['Critical', 'High', 'Medium', 'Low', 'Info'];

// Severities selected on first load — the two that warrant immediate attention.
// Also the fallback the Top Issues band and table query use when no severity is chosen.
const DEFAULT_SEVERITY: SeverityLevel[] = ['Critical', 'High'];

// Leading-dot colour per category — carried on the category stat-card tabs and
// the group headers inside the Rules filter, so both read as one categorical set.
const CATEGORY_DOT_COLOR: Record<string, string> = {
  RightSizing: 'var(--ds-blue-500)',
  InfraUpgrade: 'var(--ds-purple-500)',
  Configuration: 'var(--ds-amber-500)',
  K8sSpotRecommendation: 'var(--ds-green-500)',
};

// Display order for the Safety filter chips (stored-band keys; the label and
// dot colour come from the presentation). `unknown` collects rows whose blast
// radius was never assessed (NULL safety_band included — see applyFacetFilters
// in @api1/recommendation).
const SAFETY_ORDER = ['safe', 'review', 'risky', 'unknown'] as const;
// Sort presets for the "Sort by" control. Each maps to a real backend sort
// column so the dropdown and the column-header sort share one source of truth
// (sortField + sortDirection). Options with no backend column (e.g. a pure
// "safest first" — there is no numeric safety rank, safety_band is a text band)
// are intentionally omitted rather than shipped non-functional.
type OptimizeSortValue = 'severe' | 'savings' | 'recent';
const SORT_PRESETS: Record<OptimizeSortValue, { field: SortField; direction: SortDirection; label: string }> = {
  // severity_weight, not severity: the latter is a varchar, so Postgres orders it
  // alphabetically (Critical, High, Info, Low, Medium) and buries Medium under Low.
  // severity_weight is the ranked integer the query engine derives from it.
  severe: { field: 'severity_weight', direction: 'desc', label: 'Most severe' },
  savings: { field: 'estimated_savings', direction: 'desc', label: 'Highest savings' },
  recent: { field: 'updated_at', direction: 'desc', label: 'Last seen' },
};
const SORT_ORDER: OptimizeSortValue[] = ['severe', 'savings', 'recent'];
// Friendly label for the dropdown trigger when the active sort came from a column
// header that isn't one of the presets above (Category).
const SORT_FIELD_LABEL: Partial<Record<SortField, string>> = {
  estimated_savings: 'Highest savings',
  severity_weight: 'Most severe',
  updated_at: 'Last seen',
  category: 'Category',
};

// Pins the leading-dot to a categorical hue per severity / category row — the DS
// dot otherwise follows `tone`, and these chips need a specific shade per row.
// (Font, idle-label colour and selected-border now live in the Chip primitive.)
const dotSx = (color: string) => ({ '& [data-dot]': { backgroundColor: color, borderColor: color } });

// Shimmer placeholders for a chip filter group (severity / category / top issues)
// while its counts are loading.
const chipSkeletons = (count: number, width: number) =>
  Array.from({ length: count }, (_, i) => <Skeleton key={i} shape='rect' width={width} height={20} />);

const renderAccountGroupIcon = (provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

// Configuration is absent deliberately: it has its own tab, so a card here would
// switch the list to a category this tab no longer queries.
const WIDGET_CATEGORIES = ['RightSizing', 'InfraUpgrade', 'K8sSpotRecommendation'] as const;

function sumCategoryRows(rows: any[]): { count: number; savings: number } {
  let count = 0;
  let savings = 0;
  for (const r of rows) {
    count += r.count || 0;
    savings += r.sum_estimated_savings || 0;
  }
  return { count, savings };
}
const WIDGET_CATEGORY_LABELS: Record<string, string> = {
  RightSizing: 'Right Sizing',
  InfraUpgrade: 'Infra Upgrade',
  Configuration: 'Config',
  K8sSpotRecommendation: 'Spot Instance',
};

const WIDGET_CATEGORY_TOOLTIPS: Record<string, string> = {
  RightSizing: 'CPU and memory right-sizing recommendations for workloads based on actual usage patterns',
  InfraUpgrade: 'Infrastructure upgrade recommendations including node groups, instance types, and cluster versions',
  Configuration: 'Configuration best practices and policy compliance recommendations',
  K8sSpotRecommendation: 'Workloads eligible for Spot/preemptible instances to reduce compute costs',
};

// Map between CustomTable header labels and backend sort fields.
const HEADER_TO_SORT_FIELD: Record<string, SortField> = {
  Severity: 'severity_weight',
  Category: 'category',
  Savings: 'estimated_savings',
  'Last Seen': 'updated_at',
};
// Reverse map, used to highlight the actively-sorted column. Partial because the
// SortField type allows fields with no matching column; those leave no column
// highlighted, while the sortable columns still show their idle icon.
const SORT_FIELD_TO_HEADER: Partial<Record<SortField, string>> = {
  severity_weight: 'Severity',
  category: 'Category',
  estimated_savings: 'Savings',
  updated_at: 'Last Seen',
};

// The exact Safety chip used in the table cell, reused inside the header tooltip
// so the legend reads with the same visual vocabulary as the rows.
const safetyChip = (p: SafetyPresentation) => (
  <Chip variant='status' size='2xs' tone={p.tone} dot>
    {p.label}
  </Chip>
);

// Header tooltip for the Safety column — a lead sentence plus a chip legend for each
// blast-radius band (computed by the knowledge-graph impact pipeline; see safetyBand.ts).
// Irreversible is a row-level reading of a destructive change; the filter chips
// count such rows under the band they were graded into.
const SAFETY_HEADER_TOOLTIP = (
  <TooltipBody
    lead='What applying this calls for, from the dependency graph — how many resources depend on this one.'
    rows={[
      { term: safetyChip(presentBandOnly('safe')), description: 'No known dependents — apply now.' },
      { term: safetyChip(presentBandOnly('review')), description: 'Dependents exist, none production — glance at them first.' },
      { term: safetyChip(presentBandOnly('risky')), description: 'Production callers — apply with a safeguard.' },
      {
        term: safetyChip(presentBand('risky', 'destructive')),
        description: "Can't be undone — a last look at what still points at it. Filtered under Quick check or Plan it.",
      },
    ]}
  />
);

// A savings value rendered exactly like the table cell — reused as the example in
// the header tooltip so each scenario reads with the same green/red visual.
const savingsExample = (value: number) => (
  <Currency
    value={Math.abs(value)}
    precison={0}
    withTooltip={false}
    prefix={value < 0 ? '-$' : '$'}
    suffix='/mo'
    sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium, color: value > 0 ? ds.green[600] : ds.red[600] }}
    sxSuffix={{ fontSize: ds.text.caption, fontWeight: ds.weight.regular, color: ds.gray[500] }}
  />
);

// Header tooltip for the Savings column — a lead sentence plus a worked example of
// each scenario (money saved vs. a red −$ cost increase).
const SAVINGS_HEADER_TOOLTIP = (
  <TooltipBody
    lead='Estimated monthly cost change if you apply this recommendation.'
    rows={[
      { term: savingsExample(120), description: 'Money saved — the recommendation lowers spend.' },
      { term: savingsExample(-40), description: 'A red −$ value means it would increase spend (e.g. right-sizing up to meet demand).' },
    ]}
  />
);

// Column headers for the recommendations table. Sortable columns carry
// `sortEnabled` so CustomTable renders the sort affordance. Safety sits 5th
// (after Category) so severity → resource → recommendation read first. Safety is
// not sortable — safety_band is a text band, so an alphabetical sort isn't a
// meaningful "safest first" ordering.
const TABLE_HEADERS = [
  { name: 'Severity', width: '6%', sortEnabled: true },
  { name: 'Resource', width: '24%' },
  { name: 'Recommendation', width: '24%' },
  { name: 'Category', width: '9%', sortEnabled: true },
  { name: 'Safety', width: '9%', info: SAFETY_HEADER_TOOLTIP, infoPlacement: 'top' as const },
  { name: 'Savings', width: '10%', sortEnabled: true, align: 'left' as const, info: SAVINGS_HEADER_TOOLTIP, infoPlacement: 'top' as const },
  { name: 'Last Seen', width: '12%', sortEnabled: true, align: 'left' as const },
  { name: '', width: '12%', align: 'right' as const },
];

// Categorical hue per recommendation category — maps to DS Chip `hue` values.
const CATEGORY_HUE: Record<string, 'blue' | 'violet' | 'amber' | 'green' | 'pink' | 'teal' | 'slate'> = {
  RightSizing: 'blue',
  InfraUpgrade: 'violet',
  Configuration: 'amber',
  K8sSpotRecommendation: 'green',
  Cost: 'green',
  K8sVersionUpgrade: 'pink',
};

// Severity → DS Chip tone for the Severity filter row. These are `filter` chips
// (they carry `pressed`), so the tone only drives the leading dot — the chip's
// bg/text come from the filter-selection palette. We pick the nearest semantic
// tone here and pin the exact dot shade below so the colour is unambiguously
// correct regardless of which tone we land on.
const SEVERITY_TONE: Record<SeverityLevel, 'critical' | 'warning' | 'info' | 'neutral'> = {
  Critical: 'critical',
  High: 'critical',
  Medium: 'warning',
  Low: 'info',
  Info: 'neutral',
};

const SEVERITY_DOT_COLOR: Record<SeverityLevel, string> = {
  Critical: 'var(--ds-red-700)',
  High: 'var(--ds-red-500)',
  Medium: 'var(--ds-amber-500)',
  Low: 'var(--ds-blue-500)',
  Info: 'var(--ds-gray-400)',
};

const getTicketSourceFromCloudProvider = (cloudProvider: string | undefined): string => {
  switch ((cloudProvider || '').toLowerCase()) {
    case 'aws':
      return 'aws';
    case 'gcp':
      return 'gcp';
    case 'azure':
      return 'azure';
    default:
      return 'kubernetes';
  }
};

interface OptimizeNewPageProps {
  /**
   * Pins the page to a single category and hides the category cards, so one tab
   * can present one category with the same table, filters, detail panel and
   * actions the Recommendations tab uses. The Configuration tab is this page
   * locked to `Configuration`; the Recommendations tab passes nothing and covers
   * the savings-bearing categories.
   */
  lockedCategory?: string;
}

const OptimizeNewPage = ({ lockedCategory }: OptimizeNewPageProps = {}) => {
  // Everything this page counts and queries when no category is selected. A
  // locked tab sees only its own category; the Recommendations tab sees the
  // savings-bearing ones, Configuration having moved to its own tab.
  const pageCategories = useMemo(() => (lockedCategory ? [lockedCategory] : RECOMMENDATION_CATEGORIES), [lockedCategory]);
  const router = useRouter();
  const routerRef = useRef(router);
  routerRef.current = router;

  const { setAllCluster } = useData();

  // Accounts state: id → { name, cloud_provider }
  const [accounts, setAccounts] = useState<Record<string, { name: string; cloud_provider: string; agentConnected: boolean }>>({});

  // Summary state — split into two independent fetches so the summary cards
  // (Total Recommendations, per-category counts) stay a static overview,
  // unaffected by the category/search filters applied to the table below.
  // Cards: all categories, no search — scoped only by account.
  const [cardRows, setCardRows] = useState<any[]>([]);
  const [cardsLoading, setCardsLoading] = useState(true);
  // Severity chips + Rules filter options: raw per-(rule, severity) aggregate
  // rows, scoped by account, category, search and the safety/savings/last-seen
  // facets — matching the table below. Kept raw so the severity chip counts can
  // be re-derived client-side when the Rules selection changes (no refetch).
  const [summaryRows, setSummaryRows] = useState<any[]>([]);
  const [severityLoading, setSeverityLoading] = useState(true);
  // Safety chip counts — separate aggregate because a facet's own counts must
  // not shrink when that facet is selected.
  const [safetyRows, setSafetyRows] = useState<{ count: number; safety_band: string | null }[]>([]);
  const [safetyLoading, setSafetyLoading] = useState(true);
  // Distinguishes "the aggregate failed" from "every band is empty" — without it
  // a failed fetch mutes all four chips as if there were nothing to filter.
  const [safetyError, setSafetyError] = useState(false);

  // Bumped after a dismiss/reactivate so the severity/safety chip aggregates
  // re-fetch and stop counting the row under its old status.
  const [aggRefreshTick, setAggRefreshTick] = useState(0);

  // Table state
  const [recommendations, setRecommendations] = useState<any[]>([]);
  const [tableTotal, setTableTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [rowsPerPage, setRowsPerPage] = useState(10);
  const [tableLoading, setTableLoading] = useState(true);
  // Ticket + PR-resolution badges — fetched separately so rows can paint first.
  const [ticketMap, setTicketMap] = useState<Map<string, any>>(new Map());
  const [resolutionMap, setResolutionMap] = useState<Map<string, any>>(new Map());

  // Sort state — single source of truth shared by the "Sort by" dropdown and the
  // column-header sort. Defaults to "Most severe" (severity_weight desc), matching
  // the default dropdown selection.
  const [sortField, setSortField] = useState<SortField>('severity_weight');
  const [sortDirection, setSortDirection] = useState<SortDirection>('desc');

  // Filters state — initialised from URL query params
  const [filters, setFilters] = useState<FilterState>(() => {
    // Default to Critical + High on first load; an explicit ?severity= in the URL wins.
    const severityFromUrl = parseQueryArray(router.query.severity) as SeverityLevel[];
    return {
      severity: severityFromUrl.length > 0 ? severityFromUrl : DEFAULT_SEVERITY,
      account: accountFilterFromQuery(router.query),
      // A locked tab owns its category outright — a stale ?category= from an old
      // link cannot select a different one out from under it.
      category: lockedCategory ? [lockedCategory] : parseQueryArray(router.query.category),
      search: (router.query.search as string) || '',
      safety: parseQueryArray(router.query.safety),
      rules: parseQueryArray(router.query.rules),
      status: parseQueryArray(router.query.status),
      savings: (router.query.savings as string) || '',
      lastSeen: (router.query.seen as string) || '',
    };
  });

  // Configuration findings are emitted per resource, so the flat list runs to
  // thousands of rows for ~90 checks and carries no savings to sort on. On that
  // card the check is the unit worth reading, so the list rolls up by rule until
  // the reader picks one — which drops back into the ordinary filtered table,
  // keeping its detail panel, actions and pagination. Declared here because the
  // table's fetch effect below skips its query while the rollup is showing.
  // True whenever the list is scoped to Configuration alone — on its own tab, or
  // via the Config card before the tab existed.
  const isConfigurationOnly = filters.category.length === 1 && filters.category[0] === 'Configuration';
  // A rule selection or a resource search names specific rows, so both flip to
  // the per-resource list — the rollup groups by check and has no row for "the
  // resources matching this text".
  const showConfigRollup = isConfigurationOnly && filters.rules.length === 0 && !filters.search;

  // Local search input state — typed value, not yet applied. Mirrors ManualInvestigated pattern.
  const [searchInput, setSearchInput] = useState((router.query.search as string) || '');

  // Detail panel state
  const [selectedRec, setSelectedRec] = useState<any>(null);
  const [detailOpen, setDetailOpen] = useState(false);
  const [detailInitialTab, setDetailInitialTab] = useState(0);

  // Close the detail panel when the user navigates away (e.g. via the left nav).
  // The drawer is non-modal with no backdrop, so nothing else dismisses it on a
  // route change and it would otherwise linger over the next page.
  useEffect(() => {
    const closeDetail = () => setDetailOpen(false);
    router.events.on('routeChangeStart', closeDetail);
    return () => router.events.off('routeChangeStart', closeDetail);
  }, [router.events]);

  // Direct action modal state
  const [ticketModalRec, setTicketModalRec] = useState<any>(null);
  const [resolveModalRec, setResolveModalRec] = useState<any>(null);
  const [cliModalRec, setCliModalRec] = useState<any>(null);
  const [dismissModalRec, setDismissModalRec] = useState<any>(null);

  // NuBi chat — opens the global drawer preloaded with the row's context.
  const { openWithContext: openNubiChat } = useNubiGlobalChat();

  // Sync filters to URL
  const updateUrl = useCallback((newFilters: FilterState) => {
    const r = routerRef.current;
    const query = filtersToUrlQuery(newFilters);

    const currentHash = r.asPath.split('#')[1];
    r.replace({ pathname: r.pathname, query, ...(currentHash ? { hash: `#${currentHash}` } : {}) }, undefined, { shallow: true });
  }, []);

  const handleFiltersChange = useCallback(
    (newFilters: FilterState) => {
      setFilters(newFilters);
      setPage(0);
      updateUrl(newFilters);
    },
    [updateUrl]
  );

  // Reset every filter back to empty (the category card tabs return to All).
  // A locked tab keeps its category: clearing it would silently turn the
  // Configuration tab into the all-categories list, with no card to lock back.
  const handleClearAll = useCallback(() => {
    setSearchInput('');
    handleFiltersChange({
      severity: [],
      account: [],
      category: lockedCategory ? [lockedCategory] : [],
      search: '',
      safety: [],
      rules: [],
      status: [],
      savings: '',
      lastSeen: '',
    });
  }, [handleFiltersChange, lockedCategory]);

  // Fetch accounts
  useEffect(() => {
    apiHome
      .getCloudAccounts()
      .then((res: any) => {
        setAccounts(
          Object.fromEntries(
            res.map((v: any) => [
              v.id,
              // Same signal the connections page uses for an agent being up.
              { name: v.account_name, cloud_provider: v.cloud_provider || '', agentConnected: v.agents?.[0]?.status === 'CONNECTED' },
            ])
          )
        );
        const clusters = transformClusters(res);
        setAllCluster(clusters);
      })
      .catch(() => {
        /* accounts are non-blocking; widgets degrade gracefully */
      });
  }, []);

  // The Rules filter selects (rule_name, category) pairs (see makeRuleFilterValue).
  // Collapse the selection back to the axes the API and the client-side facet
  // narrowing actually consume: a rule_name list; an optional category list (set
  // only when every selected rule is category-scoped, so it can tighten the table
  // to the categories the dropdown showed); and a row matcher for the severity
  // chips. A legacy bare value (no category, from an old ?rules= URL) stays
  // unscoped on every axis, preserving the old rule_name-only behaviour.
  const ruleFilter = useMemo(() => {
    const ruleNames = new Set<string>();
    const categories = new Set<string>();
    const exact = new Set<string>();
    const unscoped = new Set<string>();
    let everyRuleScoped = filters.rules.length > 0;
    for (const value of filters.rules) {
      exact.add(value);
      const { ruleName, category } = parseRuleFilterValue(value);
      ruleNames.add(ruleName);
      if (category) {
        categories.add(category);
      } else {
        everyRuleScoped = false;
        unscoped.add(ruleName);
      }
    }
    return {
      ruleNames: Array.from(ruleNames),
      categories: everyRuleScoped ? Array.from(categories) : [],
      matchesRow: (row: any) => {
        if (!row?.rule_name) {
          return false;
        }
        return exact.has(makeRuleFilterValue(row.rule_name, row.category || '')) || unscoped.has(row.rule_name);
      },
    };
  }, [filters.rules]);

  // Build filter query for the API
  const buildFilterQuery = useCallback(
    (extraFilters?: Partial<FilterState>) => {
      const merged = { ...filters, ...extraFilters };
      const query: any = {};

      // No category card selected → all optimize categories.
      query.category = merged.category.length > 0 ? merged.category : pageCategories;
      query.status = merged.status.length > 0 ? merged.status : DEFAULT_STATUS;
      query.excludeRuleName = UPGRADE_PLANNER_RULES;

      if (merged.account.length > 0) {
        query.accountId = merged.account;
      }

      if (merged.severity.length > 0) {
        query.severity = merged.severity;
      }

      if (merged.search) {
        query.search = merged.search;
      }

      if (merged.safety.length > 0) {
        query.safetyBand = merged.safety;
      }
      // Savings is not a dimension of a Configuration-only list — the category is
      // $0, which is why the control is hidden there. A value carried over from
      // another tab or an old link would otherwise empty the list with nothing
      // visible to clear.
      const configurationOnly = merged.category.length === 1 && merged.category[0] === 'Configuration';
      Object.assign(query, savingsBucketToParams(configurationOnly ? '' : merged.savings), lastSeenBucketToParams(merged.lastSeen));

      return query;
    },
    [filters]
  );

  // Bucket raw per-(rule, severity) aggregate rows into per-severity totals.
  const processSummaryResults = useCallback((rows: any[]): SeveritySummaryData[] => {
    return SEVERITY_ORDER.map((sev) => {
      const sevRows = rows.filter((r: any) => r.severity === sev);
      const count = sevRows.reduce((sum: number, r: any) => sum + (r.count || 0), 0);
      const savings = sevRows.reduce((sum: number, r: any) => sum + (r.sum_estimated_savings || 0), 0);
      return { severity: sev, count, savings };
    });
  }, []);

  // Fetch summary cards — re-fetches only when the account filter changes.
  // Always requests ALL categories and no search term: the summary cards
  // (Total Recommendations, per-category counts) must stay a static
  // overview, unaffected by the category/search filters applied below.
  useEffect(() => {
    let cancelled = false;
    setCardsLoading(true);

    const accountId = filters.account.length > 0 ? filters.account : '';

    const fetchCardRows = async () => {
      try {
        const allRows = await recommendationApi.getK8sRecommendationSummaryByRuleName({
          accountId,
          category: pageCategories as any,
          excludeRuleName: UPGRADE_PLANNER_RULES,
          status: DEFAULT_STATUS,
          severity: [...SEVERITY_ORDER],
        });
        if (cancelled) {
          return;
        }
        setCardRows(Array.isArray(allRows) ? allRows : []);
      } catch {
        if (!cancelled) {
          snackbar.error('Failed to load recommendation summary. Try refreshing.');
        }
      } finally {
        if (!cancelled) {
          setCardsLoading(false);
        }
      }
    };

    fetchCardRows();
    return () => {
      cancelled = true;
    };
  }, [filters.account]);

  // Per-category card counts: always derived from the full (unfiltered) rows above.
  const categoryCounts = useMemo(() => {
    const catData: Record<string, { count: number; savings: number }> = {};
    for (const cat of WIDGET_CATEGORIES) {
      const catRows = cardRows.filter((r: any) => r.category === cat);
      catData[cat] = sumCategoryRows(catRows);
    }
    return catData;
  }, [cardRows]);

  // Fetch severity chips + Rules filter options — scoped by account, category,
  // search and the safety/savings/last-seen facets, matching the table below.
  // The Rules selection is deliberately NOT applied server-side here: these rows
  // also feed the Rules dropdown, and a facet's own options must not vanish when
  // selected. Severity chips get the rules narrowing client-side (see summaryData).
  useEffect(() => {
    let cancelled = false;
    setSeverityLoading(true);

    const accountId = filters.account.length > 0 ? filters.account : '';
    const activeCategories = filters.category.length > 0 ? filters.category : pageCategories;

    const fetchSeverityRows = async () => {
      try {
        const rows = await recommendationApi.getK8sRecommendationSummaryByRuleName({
          accountId,
          category: activeCategories as any,
          excludeRuleName: UPGRADE_PLANNER_RULES,
          search: filters.search || undefined,
          status: filters.status.length > 0 ? filters.status : DEFAULT_STATUS,
          severity: [...SEVERITY_ORDER],
          safetyBand: filters.safety.length > 0 ? filters.safety : undefined,
          ...savingsBucketToParams(isConfigurationOnly ? '' : filters.savings),
          ...lastSeenBucketToParams(filters.lastSeen),
        });
        if (cancelled) {
          return;
        }
        setSummaryRows(Array.isArray(rows) ? rows : []);
      } catch {
        if (!cancelled) {
          snackbar.error('Failed to load recommendation summary. Try refreshing.');
        }
      } finally {
        if (!cancelled) {
          setSeverityLoading(false);
        }
      }
    };

    fetchSeverityRows();
    return () => {
      cancelled = true;
    };
  }, [filters.account, filters.category, filters.search, filters.safety, filters.status, filters.savings, filters.lastSeen, aggRefreshTick]);

  // Severity chip counts — the raw aggregate narrowed client-side by the Rules
  // selection, so the chips always predict what clicking them will show.
  const summaryData = useMemo(() => {
    const rows = filters.rules.length > 0 ? summaryRows.filter((r: any) => ruleFilter.matchesRow(r)) : summaryRows;
    return processSummaryResults(rows);
  }, [summaryRows, filters.rules, ruleFilter, processSummaryResults]);

  // Fetch safety chip counts — same scope as the summary above PLUS the rules
  // selection, minus the safety facet itself.
  useEffect(() => {
    let cancelled = false;
    setSafetyLoading(true);

    const accountId = filters.account.length > 0 ? filters.account : '';
    // Same category scoping as the table (buildTableQuery): the card wins; else a
    // category-scoped rule selection tightens the bands to those categories.
    const activeCategories =
      filters.category.length > 0 ? filters.category : ruleFilter.categories.length > 0 ? ruleFilter.categories : pageCategories;

    const fetchSafetyRows = async () => {
      try {
        const rows = await recommendationApi.getK8sRecommendationSafetyGroups({
          accountId,
          category: activeCategories,
          ruleName: ruleFilter.ruleNames.length > 0 ? ruleFilter.ruleNames : undefined,
          excludeRuleName: UPGRADE_PLANNER_RULES,
          search: filters.search || undefined,
          status: filters.status.length > 0 ? filters.status : DEFAULT_STATUS,
          severity: filters.severity.length > 0 ? [...filters.severity] : [...SEVERITY_ORDER],
          ...savingsBucketToParams(isConfigurationOnly ? '' : filters.savings),
          ...lastSeenBucketToParams(filters.lastSeen),
        });
        if (cancelled) {
          return;
        }
        setSafetyRows(Array.isArray(rows) ? rows : []);
        setSafetyError(false);
      } catch {
        // Non-blocking: the safety chips fall back to countless rendering, so
        // the bands stay clickable instead of looking like empty results.
        if (!cancelled) {
          setSafetyRows([]);
          setSafetyError(true);
        }
      } finally {
        if (!cancelled) {
          setSafetyLoading(false);
        }
      }
    };

    fetchSafetyRows();
    return () => {
      cancelled = true;
    };
  }, [
    filters.account,
    filters.category,
    filters.search,
    filters.severity,
    ruleFilter,
    filters.status,
    filters.savings,
    filters.lastSeen,
    aggRefreshTick,
  ]);

  // Safety band → count. NULL / unrecognised bands roll into `unknown`, matching
  // how the table renders unassessed rows and how the unknown filter queries.
  const safetyCounts = useMemo(() => {
    const counts: Record<string, number> = { safe: 0, review: 0, risky: 0, unknown: 0 };
    for (const row of safetyRows) {
      const band = row.safety_band && counts[row.safety_band] !== undefined ? row.safety_band : 'unknown';
      counts[band] += row.count || 0;
    }
    return counts;
  }, [safetyRows]);

  // Fetch table data — used both by useEffect (with cancellation) and manual refresh calls
  const buildTableQuery = useCallback(() => {
    return {
      ...buildFilterQuery(),
      // An explicit rule selection replaces the UPGRADE_PLANNER_RULES exclusion
      // inside the API (`_in` and `_not_in` cannot coexist) — safe, because the
      // Rules options are sourced from an aggregate that already excludes them.
      ...(ruleFilter.ruleNames.length > 0 ? { ruleName: ruleFilter.ruleNames } : {}),
      // When rules are picked by their category-scoped entry (e.g. "Missing
      // Resource Requests") and no category card is narrowing the view, tighten
      // the query to those categories so the table matches the per-category
      // counts the Rules dropdown showed. The card, when set, still wins.
      ...(filters.category.length === 0 && ruleFilter.categories.length > 0 ? { category: ruleFilter.categories } : {}),
      orderBy: sortField,
      orderAsc: sortDirection === 'asc',
      limit: rowsPerPage,
      offset: page * rowsPerPage,
    };
  }, [buildFilterQuery, ruleFilter, filters.category.length, sortField, sortDirection, rowsPerPage, page]);

  const applyTableResult = useCallback((result: any) => {
    const recs = result?.data?.recommendation || [];
    const count = result?.data?.recommendation_aggregate?.aggregate?.count || 0;
    setRecommendations(recs);
    setTableTotal(count);
    // Clear stale badges before the enrichment pass repopulates them.
    setTicketMap(new Map());
    setResolutionMap(new Map());
  }, []);

  // Auto-fetch with cancellation guard on dependency change. Skipped while the
  // rollup is showing — the per-resource rows are not rendered there, and every
  // filter change would otherwise pay for a page of them.
  useEffect(() => {
    if (showConfigRollup) {
      setTableLoading(false);
      return;
    }
    let cancelled = false;
    setTableLoading(true);

    const fetchRecs = async () => {
      try {
        const result: any = await recommendationApi.getK8sRecommendation(buildTableQuery());
        if (cancelled) return;
        applyTableResult(result);
      } catch {
        if (!cancelled) snackbar.error('Failed to load recommendations. Try refreshing.');
      } finally {
        if (!cancelled) setTableLoading(false);
      }
    };

    fetchRecs();
    return () => {
      cancelled = true;
    };
  }, [buildTableQuery, applyTableResult, showConfigRollup]);

  // Second pass — ticket + PR-resolution badges, in parallel, after rows render.
  useEffect(() => {
    if (showConfigRollup || recommendations.length === 0) {
      return;
    }
    const ids = recommendations.map((r: any) => r.id);
    let cancelled = false;

    (async () => {
      try {
        const [ticketsRes, resolutions]: [any, any] = await Promise.all([
          ticketsApi.listTicketsSummary({ reference_id: ids }),
          recommendationApi.listActiveResolutionsByRecommendationIds(ids),
        ]);
        if (cancelled) return;
        const tMap = new Map<string, any>();
        (ticketsRes?.data?.tickets || []).forEach((t: any) => tMap.set(t.reference_id, t));
        setTicketMap(tMap);
        setResolutionMap(resolutions instanceof Map ? resolutions : new Map());
      } catch (err) {
        // Badges are non-critical; the table is already rendered.
        console.error('Failed to fetch ticket/resolution badges', err);
      }
    })();

    return () => {
      cancelled = true;
    };
  }, [recommendations, showConfigRollup]);

  // Manual re-fetch (e.g. after ticket creation) — no cancellation needed since it's user-initiated
  const fetchTableData = useCallback(async () => {
    setTableLoading(true);
    try {
      const result: any = await recommendationApi.getK8sRecommendation(buildTableQuery());
      applyTableResult(result);
    } catch {
      snackbar.error('Failed to load recommendations. Try refreshing.');
    } finally {
      setTableLoading(false);
    }
  }, [buildTableQuery, applyTableResult]);

  // Rows + badges merged. Same ref back when there's nothing to merge (no extra render).
  const enrichedRecommendations = useMemo(() => {
    if (ticketMap.size === 0 && resolutionMap.size === 0) return recommendations;
    return recommendations.map((r: any) => ({
      ...r,
      ticket: ticketMap.get(r.id) ?? r.ticket,
      resolution: resolutionMap.get(r.id) ?? r.resolution ?? null,
    }));
  }, [recommendations, ticketMap, resolutionMap]);

  // O(1) lookup for keeping the detail panel in sync after table refreshes.
  const recById = useMemo(() => new Map(enrichedRecommendations.map((r: any) => [r.id, r])), [enrichedRecommendations]);

  // Keep the detail drawer in sync when table data refreshes
  useEffect(() => {
    setSelectedRec((prev: any) => {
      if (!prev || !detailOpen) return prev;
      return recById.get(prev.id) ?? prev;
    });
  }, [recById, detailOpen]);

  // CSV export — replaces the legacy DownloadButton DOM-scraping path.
  // Built directly from the in-memory recommendation rows so it stays decoupled
  // from the table's render markup.
  const handleDownloadCsv = useCallback(() => {
    const escape = (v: unknown) => {
      const str = v == null ? '' : String(v);
      return `"${str.replace(/"/g, '""').replace(/[\r\n]+/g, ' ')}"`;
    };
    const headers = ['Severity', 'Resource', 'Recommendation', 'Category', 'Safety', 'Environment', 'Savings ($/mo)', 'Last Seen'];
    const rows = recommendations.map((rec: any) => {
      const accountInfo = accounts[rec.account_id];
      return [
        rec.severity || '',
        getResourceDisplayName(rec, ''),
        formatRuleName(rec.rule_name || '', rec.category),
        rec.category || '',
        presentRecommendation(rec).label,
        accountInfo?.name || '',
        rec.estimated_savings || 0,
        rec.updated_at || rec.created_at || '',
      ];
    });
    const csv = [headers, ...rows].map((row) => row.map(escape).join(',')).join('\r\n');
    const blob = new Blob([csv], { type: 'text/csv;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = 'recommendations.csv';
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
  }, [recommendations, accounts]);

  // ─── Computed: Rules filter (grouped by category, sorted by open count) ───

  // Options come from the same aggregate as the severity chips, merged across
  // the selected severities (all severities when none are selected). Keyed on
  // (rule_name, category), not rule_name alone, so a rule that spans categories
  // (pod_right_sizing: Configuration when a workload declares no requests,
  // RightSizing otherwise) becomes one row per category — each under its own
  // group, with the category-scoped label the table uses ("Missing Resource
  // Requests" vs "Pod Right Sizing") and that category's own count. The open
  // count rides in the label; `searchText` keeps search matching either name.
  const rulesFilterOptions = useMemo(() => {
    const targetSeverities: string[] = filters.severity.length > 0 ? filters.severity : [...SEVERITY_ORDER];
    const agg: Record<string, { count: number; ruleName: string; category: string }> = {};
    for (const r of summaryRows) {
      if (!r.rule_name || !targetSeverities.includes(r.severity)) {
        continue;
      }
      const category = r.category || '';
      const value = makeRuleFilterValue(r.rule_name, category);
      const entry = agg[value] || { count: 0, ruleName: r.rule_name, category };
      entry.count += r.count || 0;
      agg[value] = entry;
    }
    return Object.entries(agg)
      .sort((a, b) => b[1].count - a[1].count)
      .map(([value, entry]) => ({
        label: `${formatRuleName(entry.ruleName, entry.category)} (${entry.count})`,
        value,
        group: CATEGORY_LABELS[entry.category] || entry.category || 'Other',
        searchText: ruleNameSearchText(entry.ruleName),
      }));
  }, [summaryRows, filters.severity]);

  // Selected rules render from filter state, never by filtering the options —
  // a selected rule stays visible in the trigger even when the shrinking
  // aggregate drops it from the options list (it would otherwise silently
  // filter the table with an idle-looking control).
  const rulesFilterValue = useMemo(
    () =>
      filters.rules.map((value) => {
        const found = rulesFilterOptions.find((o) => o.value === value);
        if (found) {
          return found;
        }
        const { ruleName, category } = parseRuleFilterValue(value);
        return {
          label: formatRuleName(ruleName, category),
          value,
          group: category ? CATEGORY_LABELS[category] || category : 'Selected',
          searchText: ruleNameSearchText(ruleName),
        };
      }),
    [filters.rules, rulesFilterOptions]
  );

  // Preset options for the single-select Savings / Last-seen filters. The ''
  // ("Any" / "Any time") entry reads as no-selection in FilterDropdown, so
  // picking it clears the filter.
  const savingsFilterOptions = useMemo(() => SAVINGS_BUCKETS.map((b) => ({ label: b.label, value: b.key })), []);
  const lastSeenFilterOptions = useMemo(() => LAST_SEEN_BUCKETS.map((b) => ({ label: b.label, value: b.key })), []);

  // Category label → dot colour for the Rules dropdown group headers.
  const rulesGroupIcon = useCallback((groupLabel: string) => {
    const categoryKey = Object.keys(CATEGORY_LABELS).find((k) => CATEGORY_LABELS[k] === groupLabel);
    return (
      <Box
        component='span'
        sx={{
          width: 8,
          height: 8,
          borderRadius: '50%',
          display: 'inline-block',
          backgroundColor: categoryKey ? CATEGORY_DOT_COLOR[categoryKey] : ds.gray[400],
        }}
      />
    );
  }, []);

  // ─── Computed: Summary widget totals ───

  // Computed: Account filter options from loaded accounts.
  // Grouped by cloud provider (AWS / K8S / AZURE / GCP …) so the dropdown
  // surfaces a collapsible header per provider with the account name underneath.
  const accountFilterOptions = useMemo(
    () =>
      Object.entries(accounts).map(([id, info]) => ({
        label: info.name || id,
        value: id,
        group: (info.cloud_provider || '').toUpperCase() || 'Other',
      })),
    [accounts]
  );

  // Card totals: derived from cardRows (unfiltered by category/search) so the
  // All Recommendations card stays a static overview, same as the per-category cards.
  const cardSummaryData = useMemo(() => processSummaryResults(cardRows), [cardRows, processSummaryResults]);
  const totalCount = useMemo(() => cardSummaryData.reduce((sum, s) => sum + s.count, 0), [cardSummaryData]);
  const totalSavings = useMemo(() => cardSummaryData.reduce((sum, s) => sum + s.savings, 0), [cardSummaryData]);
  const criticalCount = useMemo(() => cardSummaryData.find((s) => s.severity === 'Critical')?.count || 0, [cardSummaryData]);
  const highCount = useMemo(() => cardSummaryData.find((s) => s.severity === 'High')?.count || 0, [cardSummaryData]);

  const hasActiveFilter = useMemo(
    () =>
      filters.severity.length > 0 ||
      filters.account.length > 0 ||
      filters.category.length > 0 ||
      filters.search.length > 0 ||
      filters.safety.length > 0 ||
      filters.rules.length > 0 ||
      filters.status.length > 0 ||
      filters.savings.length > 0 ||
      filters.lastSeen.length > 0,
    [filters]
  );

  const fixesInProgress = useFixesInProgress(enrichedRecommendations);

  // ─── Computed: Table rows for DS Table ───

  const tableRows = useMemo(
    () =>
      enrichedRecommendations.map((rec: any) => {
        const accountInfo = accounts[rec.account_id];
        return {
          id: rec.id,
          rec,
          status: rec.status || '',
          snoozedUntil: rec.snoozed_until || '',
          dismissedReason: rec.dismissed_reason || '',
          severity: (rec.severity || 'Info') as SeverityLevel,
          resourceName: getResourceDisplayName(rec),
          resourceType: rec.cloud_resourse?.type || '',
          cloudService: rec.resource_cloud_service || '',
          ruleName: formatRuleName(rec.rule_name || '', rec.category),
          brief: getRecommendationBrief(rec) || '',
          category: rec.category || '',
          accountName: accountInfo?.name || '',
          accountCloudProvider: accountInfo?.cloud_provider || '',
          savings: rec.estimated_savings || 0,
          split: rec.rule_name === 'pod_right_sizing' ? splitSavings(rec.recommendation) : null,
          safetyBand: rec.safety_band || '',
          safety: presentRecommendation(rec),
          updatedAt: rec.updated_at || rec.created_at || '',
          ticketId: rec.ticket?.ticket_id || '',
          ticketUrl: rec.ticket?.url || '',
        };
      }),
    [enrichedRecommendations, accounts]
  );

  // ─── Handlers ───

  // Rule → the categories it appears under, from the unfiltered card aggregate,
  // used to keep the Rules selection consistent with the category card tabs in
  // both directions. A rule can span categories (pod_right_sizing is
  // Configuration when a workload declares no requests at all, RightSizing
  // otherwise), so this is a set: collapsing it to the first category seen makes
  // the card click prune a rule that does belong to that category, and makes
  // picking that rule reset the card to All for no reason.
  const ruleCategoryMap = useMemo(() => {
    const map: Record<string, Set<string>> = {};
    for (const r of cardRows) {
      if (r.rule_name && r.category) {
        (map[r.rule_name] ||= new Set()).add(r.category);
      }
    }
    return map;
  }, [cardRows]);

  // Category card tabs: single-select; clicking the active card again unselects
  // back to All. Narrowing prunes selected rules from other categories (rules
  // with no known category are kept — better to over-show than silently drop).
  const handleCategoryCardClick = useCallback(
    (category: string) => {
      const isActive = filters.category.length === 1 && filters.category[0] === category;
      const nextCategory = isActive ? [] : [category];
      const nextRules =
        nextCategory.length > 0
          ? filters.rules.filter((value) => {
              const { ruleName, category: ruleCategory } = parseRuleFilterValue(value);
              // A category-scoped selection is pruned unless it belongs to the
              // clicked card; a legacy unscoped one falls back to the rule's
              // known categories (kept when unknown — over-show beats drop).
              if (ruleCategory) {
                return ruleCategory === category;
              }
              return !ruleCategoryMap[ruleName] || ruleCategoryMap[ruleName].has(category);
            })
          : filters.rules;
      handleFiltersChange({ ...filters, category: nextCategory, rules: nextRules });
    },
    [filters, handleFiltersChange, ruleCategoryMap]
  );

  // The All card always selects the full category set (no toggle — there is
  // nothing narrower to fall back to).
  const handleAllCardClick = useCallback(() => {
    if (filters.category.length > 0) {
      handleFiltersChange({ ...filters, category: [] });
    }
  }, [filters, handleFiltersChange]);

  // Multi-select: each click toggles that severity in/out of the filter set.
  // (Multi-select is group state — the Chip itself just reflects `pressed`.)
  const handleSeverityClick = useCallback(
    (severity: SeverityLevel) => {
      const next = filters.severity.includes(severity) ? filters.severity.filter((s) => s !== severity) : [...filters.severity, severity];
      handleFiltersChange({ ...filters, severity: next });
    },
    [filters, handleFiltersChange]
  );

  const handleSafetyClick = useCallback(
    (band: string) => {
      const next = filters.safety.includes(band) ? filters.safety.filter((b) => b !== band) : [...filters.safety, band];
      handleFiltersChange({ ...filters, safety: next });
    },
    [filters, handleFiltersChange]
  );

  // Rules selection — picking a rule outside the active category card widens the
  // category back to All so the table never silently hides the picked rule.
  const handleRulesChange = useCallback(
    (nextRules: string[]) => {
      const activeCategory = filters.category.length === 1 ? filters.category[0] : '';
      const crossesCategory =
        activeCategory &&
        nextRules.some((value) => {
          const { ruleName, category } = parseRuleFilterValue(value);
          // A category-scoped pick that isn't the active card crosses it; a
          // legacy unscoped pick crosses only when the rule can't appear here.
          if (category) {
            return category !== activeCategory;
          }
          return ruleCategoryMap[ruleName] && !ruleCategoryMap[ruleName].has(activeCategory);
        });
      handleFiltersChange({ ...filters, rules: nextRules, ...(crossesCategory ? { category: [] } : {}) });
    },
    [filters, handleFiltersChange, ruleCategoryMap]
  );

  const handleRowClick = (rec: any, tab = 0) => {
    setSelectedRec(rec);
    setDetailInitialTab(tab);
    setDetailOpen(true);
  };

  const configRollupAccountIds = useMemo(() => (filters.account.length > 0 ? filters.account : Object.keys(accounts)), [filters.account, accounts]);

  // Notification deep link: /optimise?id=<recommendation_id>#cost (or the legacy
  // #recommendations, aliased on the Optimise page) opens that recommendation's
  // detail panel. Fetched by id, independent of the table's
  // filters and default status, so closed or filtered-out items still open. Tracks
  // the last handled id so a different deep link arriving without a remount still
  // opens, while filter changes stripping the param don't re-trigger.
  const lastHandledDeepLinkId = useRef('');
  useEffect(() => {
    if (!router.isReady) return;
    const deepLinkId = typeof router.query.id === 'string' ? router.query.id : '';
    if (!deepLinkId || deepLinkId === lastHandledDeepLinkId.current) return;
    lastHandledDeepLinkId.current = deepLinkId;
    (async () => {
      try {
        const result: any = await recommendationApi.getK8sRecommendation({
          recommendationId: deepLinkId,
          status: [],
          limit: 1,
        });
        const rec = result?.data?.recommendation?.[0];
        if (rec) {
          // The link's hash predates the Configuration tab — producers still
          // write the Cost fragment (old #recommendations, aliased to #cost by
          // the Optimise page) for every category — so the recommendation's own
          // category decides which tab should host it. Hand off by rewriting the
          // hash rather than by setting the tab directly: the tab strip parses
          // the hash itself and would immediately put it back. ?id= is kept, so
          // the tab that takes over resolves the same recommendation and opens
          // its panel.
          const ownerFragment = rec.category === 'Configuration' ? 'configuration' : 'cost';
          const hostedHere = (lockedCategory ? 'configuration' : 'cost') === ownerFragment;
          if (!hostedHere) {
            routerRef.current.replace({ pathname: routerRef.current.pathname, query: routerRef.current.query, hash: ownerFragment }, undefined, {
              shallow: true,
            });
            return;
          }
          setSelectedRec(rec);
          setDetailInitialTab(0);
          setDetailOpen(true);
        } else {
          snackbar.error('The recommendation from your notification is no longer available.');
        }
      } catch {
        snackbar.error('Failed to open the recommendation from your notification.');
      }
    })();
  }, [router.isReady, router.query.id]);

  const buildTicketDescription = (rec: any): string => {
    const resourceName = rec.resource_name || rec.cloud_resourse?.name || '';
    const namespace = rec.resource_k8s_namespace || rec.cloud_resourse?.meta?.namespace || '';
    const details = recommendationApi.getRecommendationDetails(rec.category, rec.rule_name);
    let description = `**Recommendation**: ${details?.title || rec.rule_name}\n`;
    description += `**Category**: ${rec.category}\n`;
    description += `**Resource**: ${resourceName}\n`;
    if (namespace) description += `**Namespace**: ${namespace}\n`;
    description += `**Severity**: ${rec.severity || 'N/A'}\n`;
    if (rec.estimated_savings) {
      description += `**Estimated Savings**: $${rec.estimated_savings.toFixed(2)}/mo\n`;
    }
    if (rec.rule_name === 'pod_right_sizing' && rec.recommendation) {
      const parsedRecData = safeParseJSON(rec.recommendation);
      for (const [containerName, entries] of Object.entries(parsedRecData)) {
        if (!Array.isArray(entries)) continue;
        description += `\n**Container**: ${containerName}\n`;
        const cpu = entries.find((e: any) => e.resource === 'cpu');
        const mem = entries.find((e: any) => e.resource === 'memory');
        if (cpu) {
          description += `  CPU Request: ${cpu.allocated?.request || 'N/A'} → ${cpu.recommended?.request || 'N/A'}\n`;
          description += `  CPU Limit: ${cpu.allocated?.limit || 'N/A'} → ${cpu.recommended?.limit || 'N/A'}\n`;
        }
        if (mem) {
          description += `  Memory Request: ${formatMemory(mem.allocated?.request, 'bytes', 'mb', false) || 'N/A'} → ${
            formatMemory(mem.recommended?.request, 'bytes', 'mb', false) || 'N/A'
          } MB\n`;
          description += `  Memory Limit: ${formatMemory(mem.allocated?.limit, 'bytes', 'mb', false) || 'N/A'} → ${
            formatMemory(mem.recommended?.limit, 'bytes', 'mb', false) || 'N/A'
          } MB\n`;
        }
      }
    }
    return description;
  };

  // CustomTable sort: map header label → backend sort field.
  const handleTableSort = useCallback((nextSort: { name: string; order: string }) => {
    const field = HEADER_TO_SORT_FIELD[nextSort.name];
    if (!field) return;
    setSortField(field);
    setSortDirection(nextSort.order as SortDirection);
    setPage(0);
  }, []);

  // CustomTable pagination: 1-based page; same callback handles page + pageSize.
  const handlePaginationChange = useCallback(
    (nextPage: number, pageSize: number) => {
      if (pageSize !== rowsPerPage) {
        setRowsPerPage(pageSize);
        setPage(0);
      } else {
        setPage(nextPage - 1);
      }
    },
    [rowsPerPage]
  );

  // Current sort in CustomTable shape.
  const sortBy = useMemo(() => ({ name: SORT_FIELD_TO_HEADER[sortField], order: sortDirection }), [sortField, sortDirection]);

  // The "Sort by" dropdown reflects the shared sort state: highlight the preset
  // matching the active (field, direction), else fall back to a friendly label.
  const activeSortValue = useMemo(
    () => SORT_ORDER.find((v) => SORT_PRESETS[v].field === sortField && SORT_PRESETS[v].direction === sortDirection),
    [sortField, sortDirection]
  );
  const sortTriggerLabel = activeSortValue ? SORT_PRESETS[activeSortValue].label : SORT_FIELD_LABEL[sortField] ?? 'Sort';
  const handleSortOptionSelect = useCallback((value: OptimizeSortValue) => {
    const preset = SORT_PRESETS[value];
    setSortField(preset.field);
    setSortDirection(preset.direction);
    setPage(0);
  }, []);

  // Stable ref so askNubiAboutRec has no dep on `accounts` and doesn't invalidate tableData.
  const accountsRef = useRef(accounts);
  useEffect(() => {
    accountsRef.current = accounts;
  }, [accounts]);

  const handleDismissAction = useCallback(
    (rec: any) => {
      if (rec.status !== 'Dismissed') {
        setDismissModalRec(rec);
        return;
      }
      recommendationApi
        .updateRecommendationDismissal(rec.account_id, rec.id, { dismissed: false })
        .then((res: any) => {
          if (res?.errors?.length) {
            snackbar.error(res.errors[0]?.message || 'Failed to reactivate recommendation');
            return;
          }
          // Fail closed: an empty response means the change cannot be confirmed.
          if (!res?.data || res.data.applied === false) {
            snackbar.error(res?.data?.message || 'Failed to reactivate recommendation');
            return;
          }
          snackbar.success('Recommendation reactivated');
          setRecommendations((prev) => prev.map((r: any) => (r.id === rec.id ? { ...r, status: 'Open', snoozed_until: null } : r)));
          // A Dismissed rec is absent from the table (default status filter), so the
          // list update above can't reach the open drawer — update it directly.
          setSelectedRec((prev: any) => (prev?.id === rec.id ? { ...prev, status: 'Open', snoozed_until: null } : prev));
          // Re-fetch so the row leaves a Dismissed-filtered view (or joins an Open
          // one), and the chip aggregates stop counting it under its old status.
          fetchTableData();
          setAggRefreshTick((t) => t + 1);
        })
        .catch(() => {
          snackbar.error('Failed to reactivate recommendation');
        });
    },
    [fetchTableData]
  );

  const askNubiAboutRec = useCallback(
    (rec: any) => {
      const accountInfo = accountsRef.current[rec.account_id];
      const prompt = buildNubiOptimizePrompt({
        ruleName: formatRuleName(rec.rule_name || '', rec.category),
        category: rec.category || '',
        severity: rec.severity || 'Info',
        resourceName: getResourceDisplayName(rec, ''),
        resourceType: rec.resource_type || rec.cloud_resourse?.type || '',
        namespace: rec.resource_k8s_namespace || rec.cloud_resourse?.meta?.namespace || '',
        accountName: accountInfo?.name || '',
        estimatedSavings: rec.estimated_savings || undefined,
        brief: getRecommendationBrief(rec) || undefined,
        alarmConfig: safeParseJSON(rec.recommendation)?.alarm_config || undefined,
      });
      openNubiChat({
        accountId: rec.account_id || '',
        sessionId: `recom_${rec.id}`,
        query: prompt,
        categorySource: 'Optimize',
      });
    },
    [openNubiChat] // reads accounts via accountsRef — stable across account reloads
  );

  const { assistantName } = useTenantBranding();

  // A submitted fix changes the row's status (in progress, or closed when it
  // applied at once): reload the list, and the expanded check findings with it.
  const [fixRefreshTick, setFixRefreshTick] = useState(0);
  const refreshAfterFix = useCallback(() => {
    fetchTableData();
    setFixRefreshTick((t) => t + 1);
  }, [fetchTableData]);

  // Reused by both the row action menu and the detail panel.
  // Dismiss/snooze opens the modal; a Dismissed rec reactivates directly.
  // Memoised because ConfigRuleFindings lists it in the dependency array of the
  // useMemo that builds its rows: an inline literal is a new reference every
  // render of this page, which would rebuild the whole findings table each time.
  // The setters are useState setters and stable, so only the two callbacks and
  // the branding string belong in the deps.
  const configRowActions = useMemo(
    () => ({
      assistantName,
      onAskNubi: askNubiAboutRec,
      onResolve: setResolveModalRec,
      onCreateTicket: setTicketModalRec,
      onCopyCli: setCliModalRec,
      onDismiss: handleDismissAction,
      refreshKey: fixRefreshTick,
    }),
    [assistantName, askNubiAboutRec, handleDismissAction, fixRefreshTick]
  );

  // CustomTable row data. Each row is an array of `{ component }` cell objects,
  // one per TABLE_HEADERS column, holding the same content the DS Table columns
  // rendered. The first cell carries `drilldownQuery` so `onRowClick` receives
  // the recommendation. Closes over handlers + branding.
  const tableData = useMemo(
    () =>
      tableRows.map((row) => {
        const providerLabel = row.cloudService === 'kubernetes' ? 'K8s' : row.cloudService ? row.cloudService.toUpperCase() : '';
        const providerSlug = row.accountCloudProvider || (row.cloudService === 'kubernetes' ? 'K8S' : row.cloudService.toUpperCase());

        return [
          // Severity
          {
            drilldownQuery: { rec: row.rec },
            component: <SeverityIcon level={row.severity.toLowerCase() as DsSeverityLevel} size={12} aria-label={row.severity} />,
          },
          // Resource
          {
            component: (
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
                <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
                  <Box component='span' sx={{ color: ds.gray[700] }}>
                    {row.resourceName}
                  </Box>
                  <CopyButton text={row.resourceName} size='xs' tone='ghost' />
                </Box>
                {(providerLabel || row.accountName || row.resourceType) && (
                  <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1], color: ds.gray[500] }}>
                    {providerLabel && <CloudProviderIcon cloud_provider={providerSlug} height='14px' width='14px' />}
                    {row.accountName && <Box component='span'>{row.accountName}</Box>}
                    {row.accountName && row.resourceType && (
                      <Box component='span' sx={{ color: ds.gray[400] }}>
                        |
                      </Box>
                    )}
                    {row.resourceType && <Box component='span'>{row.resourceType}</Box>}
                  </Box>
                )}
                {row.ticketId && (
                  <Box>
                    <TicketLink ticketURL={row.ticketUrl} ticketID={row.ticketId} />
                  </Box>
                )}
                {row.status === 'Dismissed' && (
                  <Tooltip title={row.dismissedReason ? `Reason: ${row.dismissedReason}` : ''} placement='top'>
                    <Box component='span' sx={{ alignSelf: 'flex-start' }}>
                      <Chip variant='status' size='2xs' tone='neutral' dot>
                        {dismissalLabel(row.snoozedUntil)}
                      </Chip>
                    </Box>
                  </Tooltip>
                )}
              </Box>
            ),
          },
          // Recommendation
          {
            component: (
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)', maxWidth: ds.space.mul(0, 130) }}>
                {row.brief && <OverflowTooltip text={row.brief} sx={{ color: ds.gray[700] }} placement='top' enterDelay={400} />}
                <Box
                  component='span'
                  sx={{
                    display: 'inline-block',
                    maxWidth: '100%',
                    overflow: 'hidden',
                    textOverflow: 'ellipsis',
                    whiteSpace: 'nowrap',
                    color: ds.gray[500],
                  }}
                >
                  {row.ruleName}
                </Box>
              </Box>
            ),
          },
          // Category
          {
            component: row.category ? (
              <Chip variant='tag' size='xs' hue={CATEGORY_HUE[row.category] || 'slate'}>
                {CATEGORY_LABELS[row.category] || row.category}
              </Chip>
            ) : null,
          },
          // Safety band (knowledge-graph blast radius)
          {
            component: row.safetyBand ? (
              <Chip variant='status' size='2xs' tone={row.safety.tone} dot>
                {row.safety.label}
              </Chip>
            ) : (
              <Tooltip title='Blast radius not assessed for this recommendation' placement='top'>
                <Box component='span' sx={{ color: ds.gray[400], cursor: 'default' }}>
                  —
                </Box>
              </Tooltip>
            ),
          },
          // Savings
          {
            component:
              row.split && Math.round(row.split.gross) >= 1 && Math.round(row.split.cost) >= 1 ? (
                <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start' }}>
                  <Currency
                    value={Math.abs(row.savings)}
                    precison={0}
                    withTooltip={false}
                    prefix={row.savings < 0 ? '-$' : '$'}
                    suffix='/mo'
                    sx={{
                      fontSize: ds.text.body,
                      fontWeight: ds.weight.medium,
                      color: Math.round(Math.abs(row.savings)) < 1 ? ds.gray[700] : row.savings > 0 ? ds.green[600] : ds.red[600],
                    }}
                    sxSuffix={{ fontSize: ds.text.caption, fontWeight: ds.weight.regular, color: ds.gray[500] }}
                  />
                  <Box component='span' sx={{ fontSize: ds.text.caption, whiteSpace: 'nowrap' }}>
                    <Box component='span' sx={{ color: ds.green[600] }}>
                      +${Math.round(row.split.gross)}
                    </Box>
                    <Box component='span' sx={{ color: ds.gray[400] }}>
                      {' '}
                      /{' '}
                    </Box>
                    <Box component='span' sx={{ color: ds.red[600] }}>
                      −${Math.round(row.split.cost)}
                    </Box>
                  </Box>
                </Box>
              ) : row.savings !== 0 ? (
                <Currency
                  value={Math.abs(row.savings)}
                  precison={0}
                  withTooltip={false}
                  prefix={row.savings < 0 ? '-$' : '$'}
                  suffix='/mo'
                  sx={{
                    fontSize: ds.text.body,
                    fontWeight: ds.weight.medium,
                    color: row.savings > 0 ? ds.green[600] : ds.red[600],
                  }}
                  sxSuffix={{
                    fontSize: ds.text.caption,
                    fontWeight: ds.weight.regular,
                    color: ds.gray[500],
                  }}
                />
              ) : isUnestimatedNativeCostFinding(row.category, row.rec?.rule_name, row.savings) ? (
                <Tooltip title='The cloud provider flags this as a cost finding but gives no savings figure' placement='top'>
                  <Box component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[500], cursor: 'default', whiteSpace: 'nowrap' }}>
                    Not estimated
                  </Box>
                </Tooltip>
              ) : (
                <Box component='span' sx={{ color: ds.gray[400] }}>
                  —
                </Box>
              ),
          },
          // Last Seen
          {
            component: <Datetime value={row.updatedAt} />,
          },
          // Actions
          {
            component: (
              <RowActions
                rowId={row.id}
                rec={row.rec}
                fix={fixesInProgress.get(row.id)}
                ticketId={row.ticketId}
                assistantName={assistantName}
                onAskNubi={askNubiAboutRec}
                onResolve={setResolveModalRec}
                onCreateTicket={setTicketModalRec}
                onCopyCli={setCliModalRec}
                onDismiss={handleDismissAction}
              />
            ),
          },
        ];
      }),
    [tableRows, fixesInProgress, assistantName, askNubiAboutRec, setResolveModalRec, setTicketModalRec, setCliModalRec, handleDismissAction]
  );

  return (
    <Box sx={{ p: '0px' }} data-testid='optimize-new-page'>
      {/* Summary widgets. A locked tab is already one category, so the cards —
          which exist to switch between categories — have nothing to offer. */}
      {!lockedCategory && (
        <Box sx={{ display: 'flex', gap: ds.space[3], mt: ds.space[4] }}>
          <Card id='optimize-card-savings' size='sm' sx={{ flex: 1, minWidth: 0 }}>
            <Stat
              size='md'
              label='Total Savings'
              info={{ tooltip: 'Total estimated monthly savings if all recommendations are applied' }}
              value={cardsLoading ? '…' : <CostCallout size='lg' tone='high-savings' value={totalSavings} period='/ mo' />}
            />
          </Card>
          <Card
            id='optimize-card-all'
            interactive
            pressed={filters.category.length === 0}
            size='sm'
            data-testid='optimize-card-all'
            onClick={handleAllCardClick}
            sx={cardTabSx(filters.category.length === 0, false)}
          >
            <Stat
              size='md'
              label='All Recommendations'
              info={{ tooltip: 'Total number of active optimization recommendations across all categories. Click to show every category.' }}
              value={
                cardsLoading ? (
                  '…'
                ) : (
                  <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[2] }}>
                    <Box component='span'>{totalCount.toLocaleString()}</Box>
                    {(criticalCount > 0 || highCount > 0) && (
                      <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
                        {criticalCount > 0 && (
                          <Chip size='2xs' tone='critical' dot aria-label={`${criticalCount} critical`}>
                            {criticalCount.toLocaleString()}
                          </Chip>
                        )}
                        {highCount > 0 && (
                          <Chip size='2xs' tone='warning' dot aria-label={`${highCount} high`}>
                            {highCount.toLocaleString()}
                          </Chip>
                        )}
                      </Box>
                    )}
                  </Box>
                )
              }
            />
          </Card>

          {WIDGET_CATEGORIES.map((cat) => {
            const catCount = categoryCounts[cat]?.count || 0;
            const catSavings = categoryCounts[cat]?.savings || 0;
            const pressed = filters.category.length === 1 && filters.category[0] === cat;
            const muted = catCount === 0 && !pressed && !cardsLoading;
            const card = (
              <Card
                key={cat}
                interactive
                disabled={muted}
                pressed={pressed}
                size='sm'
                data-testid={`optimize-card-${cat.toLowerCase()}`}
                onClick={() => handleCategoryCardClick(cat)}
                sx={cardTabSx(pressed, muted)}
              >
                <Stat
                  size='md'
                  label={WIDGET_CATEGORY_LABELS[cat]}
                  info={{ tooltip: `${WIDGET_CATEGORY_TOOLTIPS[cat]} Click to filter the list; click again to unselect.` }}
                  value={
                    cardsLoading ? (
                      '…'
                    ) : (
                      <Box sx={{ display: 'inline-flex', alignItems: 'baseline', gap: ds.space[2] }}>
                        <Box component='span'>{catCount.toLocaleString()}</Box>
                        {catSavings > 0 && <CostCallout size='sm' tone='low-savings' value={catSavings} period='/ mo' />}
                      </Box>
                    )
                  }
                />
              </Card>
            );
            return muted ? (
              <Tooltip key={cat} title='No open recommendations' placement='top'>
                {card}
              </Tooltip>
            ) : (
              card
            );
          })}
        </Box>
      )}

      <ListingLayout id='optimize-recommendations' sx={{ mt: ds.space[4] }}>
        <ListingLayout.Toolbar
          sx={{ padding: `${ds.space[3]} ${ds.space[4]}` }}
          actions={
            <>
              {/* The presets sort the per-resource list; the rollup is ordered by
                  blast radius, so the control has nothing to act on there. */}
              {!showConfigRollup && (
                <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[2] }}>
                  <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600], fontWeight: ds.weight.medium }}>Sort by</Typography>
                  <DropdownMenu
                    align='end'
                    size='sm'
                    items={SORT_ORDER.map((value) => ({
                      id: `optimize-sort-${value}`,
                      label: SORT_PRESETS[value].label,
                      active: activeSortValue === value,
                      onSelect: () => handleSortOptionSelect(value),
                    }))}
                    trigger={
                      <Button
                        id='optimize-sort-trigger'
                        tone='secondary'
                        size='sm'
                        icon={<KeyboardArrowDownIcon />}
                        iconPlacement='end'
                        aria-label='Sort recommendations'
                      >
                        {sortTriggerLabel}
                      </Button>
                    }
                  />
                </Box>
              )}
              {/* The export is built from the per-resource rows, which the rollup
                  does not load — exporting them here would hand the reader a file
                  that does not match the checks on screen. Open a check first. */}
              {!showConfigRollup && (
                <Button
                  id='optimize-download'
                  tone='secondary'
                  size='sm'
                  composition='icon-only'
                  icon={<FileDownloadOutlinedIcon />}
                  aria-label='Download recommendations as CSV'
                  onClick={handleDownloadCsv}
                />
              )}
            </>
          }
        >
          <SearchInput
            id='optimize-search'
            value={searchInput}
            onChange={(next: string) => {
              setSearchInput((prev: string) => {
                if (prev.trim() !== '' && next.trim() === '') {
                  handleFiltersChange({ ...filters, search: '' });
                }
                return next;
              });
            }}
            onEnterPress={() => handleFiltersChange({ ...filters, search: searchInput.trim() })}
            onClear={() => {
              setSearchInput('');
              handleFiltersChange({ ...filters, search: '' });
            }}
            label='Search resource…'
          />
          <FilterDropdown
            id='optimize-account-filter'
            label='Account'
            multiple
            grouped
            groupIcon={renderAccountGroupIcon}
            options={accountFilterOptions}
            value={accountFilterOptions.filter((o) => filters.account.includes(o.value))}
            onSelect={(_e: any, items: any) => {
              const next = (Array.isArray(items) ? items : []).map((it: any) => it.value);
              handleFiltersChange({ ...filters, account: next });
            }}
          />
          <FilterDropdown
            id='optimize-rules-filter'
            label='Rules'
            searchPlaceholder='Search rules…'
            multiple
            grouped
            groupIcon={rulesGroupIcon}
            isOptionsLoading={severityLoading}
            options={rulesFilterOptions}
            value={rulesFilterValue}
            onSelect={(_e: any, items: any) => {
              handleRulesChange((Array.isArray(items) ? items : []).map((it: any) => it.value));
            }}
          />
          {/* Configuration findings carry no savings, so every bucket here would
              empty the list. Offered only where there is money to filter on. */}
          {!isConfigurationOnly && (
            <FilterDropdown
              id='optimize-savings-filter'
              label='Savings'
              options={savingsFilterOptions}
              value={savingsFilterOptions.find((o) => o.value === filters.savings && o.value !== '') || null}
              onSelect={(_e: any, item: any) => {
                const next = (item && typeof item === 'object' ? item.value : item) || '';
                handleFiltersChange({ ...filters, savings: next });
              }}
            />
          )}
          <FilterDropdown
            id='optimize-last-seen-filter'
            label='Last seen'
            options={lastSeenFilterOptions}
            value={lastSeenFilterOptions.find((o) => o.value === filters.lastSeen && o.value !== '') || null}
            onSelect={(_e: any, item: any) => {
              const next = (item && typeof item === 'object' ? item.value : item) || '';
              handleFiltersChange({ ...filters, lastSeen: next });
            }}
          />
          <FilterDropdown
            id='optimize-status-filter'
            label='Status'
            multiple
            options={STATUS_FILTER_OPTIONS}
            value={STATUS_FILTER_OPTIONS.filter((o) => filters.status.includes(o.value))}
            onSelect={(_e: any, items: any) => {
              const next = (Array.isArray(items) ? items : []).map((it: any) => it.value);
              handleFiltersChange({ ...filters, status: next });
            }}
          />
          {hasActiveFilter && (
            <Button id='optimize-clear-filters' tone='link' size='xs' icon={<CloseIcon sx={{ fontSize: 12 }} />} onClick={handleClearAll}>
              Clear all
            </Button>
          )}
        </ListingLayout.Toolbar>

        {/* Severity + Safety chip row */}
        <Box
          sx={{
            display: 'flex',
            alignItems: 'center',
            gap: ds.space[2],
            padding: `${ds.space[3]} ${ds.space[4]} ${ds.space[2]} ${ds.space[4]}`,
            flexWrap: 'wrap',
          }}
          data-testid='severity-summary-bar'
        >
          <Typography
            sx={{
              fontSize: ds.text.caption,
              color: ds.gray[500],
              fontWeight: ds.weight.semibold,
              letterSpacing: '0.5px',
              textTransform: 'uppercase',
              mr: ds.space[1],
            }}
          >
            Severity
          </Typography>
          {severityLoading
            ? chipSkeletons(5, 88)
            : summaryData.map((item) => {
                const isActive = filters.severity.includes(item.severity);
                const muted = item.count === 0 && !isActive;
                const chip = (
                  <Chip
                    key={item.severity}
                    size='sm'
                    pressed={isActive}
                    disabled={muted}
                    onClick={muted ? undefined : () => handleSeverityClick(item.severity)}
                    dot
                    tone={SEVERITY_TONE[item.severity]}
                    count={item.count}
                    highlightCount
                    data-testid={`severity-chip-${item.severity.toLowerCase()}`}
                    sx={dotSx(SEVERITY_DOT_COLOR[item.severity])}
                  >
                    {item.severity}
                  </Chip>
                );
                return muted ? (
                  <Tooltip key={item.severity} title='No open recommendations' placement='top'>
                    <Box component='span' sx={{ display: 'inline-flex' }}>
                      {chip}
                    </Box>
                  </Tooltip>
                ) : (
                  chip
                );
              })}

          {/* Divider between the severity and safety chip groups */}
          <Box
            aria-hidden='true'
            sx={{ width: '1px', alignSelf: 'stretch', backgroundColor: ds.gray[200], mx: ds.space[1], minHeight: ds.space[4] }}
          />

          <Typography
            sx={{
              fontSize: ds.text.caption,
              color: ds.gray[500],
              fontWeight: ds.weight.semibold,
              letterSpacing: '0.5px',
              textTransform: 'uppercase',
              mr: ds.space[1],
            }}
          >
            Safety
          </Typography>
          {safetyLoading
            ? chipSkeletons(4, 88)
            : SAFETY_ORDER.map((band) => {
                const presentation = presentBandOnly(band);
                const isActive = filters.safety.includes(band);
                // Counts are unknown when the aggregate failed — render the band
                // countless and clickable rather than muting it as if it were empty.
                const count = safetyError ? undefined : safetyCounts[band] || 0;
                const muted = count === 0 && !isActive;
                const chip = (
                  <Chip
                    key={band}
                    size='sm'
                    pressed={isActive}
                    disabled={muted}
                    onClick={muted ? undefined : () => handleSafetyClick(band)}
                    dot
                    tone={presentation.tone}
                    count={count}
                    highlightCount={count !== undefined}
                    data-testid={`safety-chip-${band}`}
                    sx={dotSx(safetyDotColor(presentation.tone))}
                  >
                    {presentation.label}
                  </Chip>
                );
                return muted ? (
                  <Tooltip key={band} title='No open recommendations' placement='top'>
                    <Box component='span' sx={{ display: 'inline-flex' }}>
                      {chip}
                    </Box>
                  </Tooltip>
                ) : (
                  chip
                );
              })}
        </Box>

        <ListingLayout.Body>
          {showConfigRollup ? (
            <ConfigRuleRollup
              accountId={configRollupAccountIds}
              status={filters.status.length > 0 ? filters.status : DEFAULT_STATUS}
              severity={filters.severity}
              safety={filters.safety}
              lastSeen={filters.lastSeen}
              accounts={accounts}
              onSelectRecommendation={handleRowClick}
              rowActions={configRowActions}
            />
          ) : (
            <CustomTable
              id='optimize-recommendations-table'
              headers={TABLE_HEADERS}
              tableData={tableData}
              loading={tableLoading}
              rowsPerPage={rowsPerPage}
              totalRows={tableTotal}
              pageNumber={page + 1}
              onPageChange={handlePaginationChange}
              sort={sortBy}
              onSortChange={handleTableSort}
              onRowClick={(query: any) => query?.rec && handleRowClick(query.rec)}
              showEmptyStateText
              emptyStateText={
                hasActiveFilter
                  ? 'No recommendations match these filters. Try clearing one of the filters to see more results.'
                  : 'No active recommendations. Your infrastructure looks well-optimised — check back after the next scan.'
              }
            />
          )}
        </ListingLayout.Body>
      </ListingLayout>

      {/* Detail panel */}
      <RecommendationDetailPanel
        open={detailOpen}
        onClose={() => setDetailOpen(false)}
        recommendation={selectedRec}
        accounts={accounts}
        initialTab={detailInitialTab}
        onCreateTicket={(rec) => setTicketModalRec(rec)}
        onDismiss={handleDismissAction}
        onResolve={(rec) => setResolveModalRec(rec)}
        onCopyCli={(rec) => setCliModalRec(rec)}
        onAskNubi={(rec) => {
          const accountInfo = accounts[rec.account_id];
          const prompt = buildNubiOptimizePrompt({
            ruleName: formatRuleName(rec.rule_name || '', rec.category),
            category: rec.category || '',
            severity: rec.severity || 'Info',
            resourceName: rec.resource_name || rec.cloud_resourse?.name || rec.account_object_id || '',
            resourceType: rec.resource_type || rec.cloud_resourse?.type || '',
            namespace: rec.resource_k8s_namespace || rec.cloud_resourse?.meta?.namespace || '',
            accountName: accountInfo?.name || '',
            estimatedSavings: rec.estimated_savings || undefined,
            brief: getRecommendationBrief(rec) || undefined,
            alarmConfig: safeParseJSON(rec.recommendation)?.alarm_config || undefined,
          });
          setDetailOpen(false);
          openNubiChat({
            accountId: rec.account_id || '',
            sessionId: `recom_${rec.id}`,
            query: prompt,
            categorySource: 'Optimize',
          });
        }}
      />

      {/* Dismiss / snooze modal */}
      {dismissModalRec && (
        <DismissModal
          rec={dismissModalRec}
          onClose={() => setDismissModalRec(null)}
          onSuccess={(recId: string) => {
            setDismissModalRec(null);
            setDetailOpen(false);
            setRecommendations((prev) => prev.filter((r: any) => r.id !== recId));
            // Keep the pagination total and the chip aggregates honest.
            fetchTableData();
            setAggRefreshTick((t) => t + 1);
          }}
        />
      )}

      {/* Direct Create Ticket modal */}
      {ticketModalRec && (
        <TicketCreatePopupForm
          open={!!ticketModalRec}
          handleClose={() => setTicketModalRec(null)}
          onClose={() => setTicketModalRec(null)}
          onSuccess={({ ticketId, url }: { ticketId?: string; url?: string } = {}) => {
            const recId = ticketModalRec?.id;
            const recAccountId = ticketModalRec?.account_id;
            setTicketModalRec(null);
            if (recId) {
              setRecommendations((prev) => prev.map((rec: any) => (rec.id === recId ? { ...rec, ticket: { ticket_id: ticketId, url } } : rec)));
            }
            // Record the ticket as a resolution attempt so the recommendation is
            // claimed and the Resolutions tab shows the delegation. Best-effort:
            // the ticket exists either way.
            if (recId && recAccountId && ticketId) {
              recommendationApi
                .createTicketResolution(recAccountId, recId, String(ticketId))
                .then((res) => {
                  if (!res?.errors?.length) refreshAfterFix();
                })
                .catch((e: unknown) => {
                  console.error('failed to record ticket resolution', e);
                });
            }
          }}
          onFailure={(error: string) => {
            snackbar.error(error || 'Failed to create ticket');
          }}
          ticketData={{
            subject: `${ticketModalRec.category} - ${
              recommendationApi.getRecommendationDetails(ticketModalRec.category, ticketModalRec.rule_name)?.title || ticketModalRec.rule_name
            }: ${getResourceDisplayName(ticketModalRec, '')}`,
            description: buildTicketDescription(ticketModalRec),
            accountId: ticketModalRec.account_id || '',
          }}
          ticketUrl={{}}
          reference={{
            id: ticketModalRec.id,
            type: getTicketSourceFromCloudProvider(accounts[ticketModalRec.account_id]?.cloud_provider),
          }}
        />
      )}

      {/* Direct Resolve modal. The three agent fixes that are not pod
          right-sizing have their own confirm surface. */}
      {resolveModalRec && k8sActionFor(resolveModalRec) && (
        <K8sActionModal
          open
          onClose={() => setResolveModalRec(null)}
          recommendation={resolveModalRec}
          agentConnected={accounts[resolveModalRec.account_id]?.agentConnected}
          onSuccess={refreshAfterFix}
        />
      )}
      {resolveModalRec && cloudActionFor(resolveModalRec) && (
        <CloudActionModal open onClose={() => setResolveModalRec(null)} recommendation={resolveModalRec} onSuccess={refreshAfterFix} />
      )}
      {resolveModalRec && isSpotRecommendation(resolveModalRec) && (
        <SpotActionModal open onClose={() => setResolveModalRec(null)} recommendation={resolveModalRec} onCreateTicket={setTicketModalRec} />
      )}
      {resolveModalRec && !k8sActionFor(resolveModalRec) && !cloudActionFor(resolveModalRec) && !isSpotRecommendation(resolveModalRec) && (
        <ResolveModal
          open={!!resolveModalRec}
          onClose={() => setResolveModalRec(null)}
          recommendation={resolveModalRec}
          clusterName={accounts[resolveModalRec.account_id]?.name}
          // ResolveModal fires its own action-specific toast (deploy fix / auto-optimize rule); close and refresh the list to reflect the new status.
          onSuccess={() => {
            setResolveModalRec(null);
            refreshAfterFix();
          }}
        />
      )}

      {/* CLI Command modal */}
      {cliModalRec && <CliCommandModal rec={cliModalRec} onClose={() => setCliModalRec(null)} />}
    </Box>
  );
};

export default OptimizeNewPage;
