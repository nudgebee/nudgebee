import dynamic from 'next/dynamic';
import AnchorComponent from '@components/common/navigation/AnchorComponent';
import PermissionDeniedContent from '@components/common/navigation/PermissionDeniedContent';
import ErrorBoundary from '@shared/ErrorBoundary';
import KubernetesEventsTable, { getTroubleshootEventsFilterStorageKey } from '@components/events/KubernetesEvents';
import KubernetesGroupedEventsTable from '@components/k8s/details/groupedevents/KubernetesGroupedEventsTable';
import TroubleshootSummary from '@components/troubleshoot/TroubleshootSummary';
import NubiBriefing from '@components/troubleshoot/briefing/NubiBriefing';
import BriefingFilters from '@components/troubleshoot/briefing/BriefingFilters';
import { Box, CircularProgress } from '@mui/material';
import { Card } from '@ui/Card';
import { useMemo, useState, useEffect } from 'react';
import AutoInvestigated from '@components/troubleshoot/AutoInvestigated';
import ManualInvestigated from '@components/troubleshoot/ManualInvestigated';
import EventResolutions from '@components/troubleshoot/EventResolutions';
import TroubleshootAnalytics from '@components/troubleshoot/analytics/TroubleshootAnalytics';
import Tabs from '@shared/navigation/Tabs';
import {
  AllEventsIcon,
  GroupedEventsIcon,
  PodErrorsIcon,
  ManualTriggerIconBlue,
  AutomateBlue,
  SearchBlueIcon,
  AlertManagerIcon,
  RecommendationResolutionIcon,
  ServiceMapsIcon,
} from '@assets';
import TriageRulesManager from '@components/triage/TriageRulesManager';
import ThresholdSuggestionsManager from '@components/triage/ThresholdSuggestionsManager';
import IncidentsTab from '@components/troubleshoot/IncidentsTab';
import { useRouter } from 'next/router';
import { clearPersistedFilters } from '@hooks/usePersistedFilters';
import { getLast24Hrs } from '@lib/datetime';
import {
  isGrantsOnlyUser,
  hasPermission,
  hasGrantOnAccount,
  hasAnyAccountScopedGrant,
  hasFeatureAccess,
  missingPermissionMessage,
  getCurrentTenant,
} from '@lib/auth';

// Knowledge Graph pulls in reactflow and only renders under the third tab, so a
// static import shipped the graph bundle in this page's chunk for every visitor
// — including the ones who never leave All Events. Load it on demand instead.
// The chunk is large, so without a fallback the tab paints blank until it lands.
const KnowledgeGraphServiceMapWrapper = dynamic(() => import('@components/knowledge-graph/KnowledgeGraph'), {
  ssr: false,
  loading: () => (
    <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', minHeight: 400 }}>
      <CircularProgress size={28} />
    </Box>
  ),
});

// Single source of truth for every tab/sub-tab this page renders, mirroring the
// tab/sub-tab config in [KubernetesDetails].jsx: each top-level entry carries
// `value` (-> selectedTab) and `fragment` (top-level hash segment), plus a
// nested `tabOptions` array whose own `value`/`fragment` drive selectedSubTab
// and the `parent/child` URL hash. Static (module scope, not component state)
// since — unlike KubernetesDetails' tabOptions — nothing here needs runtime
// mutation (counts, disabled flags, etc). Knowledge Graph is on for every
// tenant (the opt-out flag was removed in V776; the graph is rebuilt hourly),
// so its tab is always shown.
const filterOptions = [
  {
    name: 'All Events',
    fragment: 'all-events',
    value: 0,
    icon: AllEventsIcon,
    tabOptions: [
      { value: 0, text: 'Triage Inbox', fragment: 'fingerprint', icon: PodErrorsIcon, id: 'tab-fingerprint' },
      { value: 1, text: 'Events', fragment: 'all', icon: AllEventsIcon, id: 'tab-all-events' },
      { value: 2, text: 'Events group by type', fragment: 'event-type', icon: GroupedEventsIcon, id: 'tab-event-type' },
      { value: 3, text: 'Events group by app', fragment: 'event-app', icon: GroupedEventsIcon, id: 'tab-event-app' },
      { value: 4, text: 'Triage Rules', fragment: 'triage-rules', icon: AlertManagerIcon, id: 'tab-triage-rules' },
      { value: 5, text: 'Alert Tuning', fragment: 'threshold-suggestions', icon: AlertManagerIcon, id: 'tab-threshold-suggestions' },
      { value: 6, text: 'Incidents', fragment: 'incidents', icon: GroupedEventsIcon, id: 'tab-incidents' },
    ],
  },
  {
    name: 'Investigations',
    fragment: 'investigations',
    value: 1,
    icon: SearchBlueIcon,
    tabOptions: [
      { value: 0, text: 'Auto Investigated', fragment: 'auto-investigated', icon: AutomateBlue, id: 'tab-auto-investigated' },
      { value: 1, text: 'Manual Investigated', fragment: 'manual-investigated', icon: ManualTriggerIconBlue, id: 'tab-manual-investigated' },
    ],
  },
  // Event Resolutions was an All Events sub-tab; promoted to its own top-level
  // destination beside Investigations. No tabOptions — it owns its whole pane,
  // like Knowledge Graph and Analytics.
  {
    name: 'Event Resolutions',
    fragment: 'event-resolutions',
    value: 2,
    icon: RecommendationResolutionIcon,
    iconSize: 16,
  },
  {
    name: 'Knowledge Graph',
    fragment: 'kg',
    value: 3,
    icon: ServiceMapsIcon,
    iconSize: 16,
  },
  // Analytics is a top-level destination, not a view of the events list: it
  // answers "is the estate getting better" rather than "what fired". No
  // tabOptions — it owns its whole pane, like Knowledge Graph.
  {
    name: 'Analytics',
    fragment: 'analytics',
    value: 4,
    icon: GroupedEventsIcon,
    iconSize: 16,
  },
];

// AnchorComponent renders its own sub-tab bar whenever a filterOptions entry
// carries `tabOptions` (see AnchorComponent.jsx). This page renders its own
// sub-tab row instead — with the summary widget cards sandwiched in between —
// so strip `tabOptions` before handing the list to AnchorComponent to avoid a
// duplicate second tab row. It only needs the plain fragment/value pairs to
// highlight the correct top-level pill. The per-user disabled flags for the
// Investigations / Knowledge Graph tabs are stamped inside the component below.

const TroubleshootPage = () => {
  // selectedTab is the parent-tab selection (0 = All Events, 1 = Investigations,
  // 2 = Event Resolutions, 3 = Knowledge Graph, 4 = Analytics); selectedSubTab
  // indexes into that parent's own tabOptions above (only All Events and
  // Investigations carry sub-tabs). Investigations and Event Resolutions were
  // both promoted from sub-tabs inside "All Events" to their own top-level tabs.
  const [selectedTab, setSelectedTab] = useState(null);
  const [selectedSubTab, setSelectedSubTab] = useState(null);
  // Bumped on each summary-widget click so the Events tab remounts and re-reads
  // the URL filters even when it is already the active tab. Kept separate from
  // the sub-tabs' own router writes so their internal filtering never forces
  // a remount.
  const [widgetNonce, setWidgetNonce] = useState(0);
  // One 24h window, frozen at page load, shared by the summary cards and the
  // Events drill-down so both query the identical interval. Derived from a
  // single `now` so the current/previous boundaries line up exactly. Frozen
  // (not live) matches the cards' existing snapshot semantics — they fetch once
  // on mount — and the user can still widen the range from the list's own date
  // picker after drilling in.
  const [summaryRange] = useState(() => {
    const endDate = new Date();
    const startDate = getLast24Hrs(endDate);
    return { startDate, endDate, previousStartDate: getLast24Hrs(startDate), previousEndDate: startDate };
  });
  const router = useRouter();

  // The page-level scope, as a string, so it can drive the sub-tab remount key.
  const scopeKey = `${router.query.accountIds ?? ''}|${router.query.start_time ?? ''}|${router.query.end_time ?? ''}`;

  // Gate each tab on the permission backing its primary API: All Events / Event
  // Resolutions / Analytics read events:Read; Investigations reads
  // ai_list_conversations (→ ai_conversations:Read); Knowledge Graph reads
  // kg_get_complete_graph (→ kg:Read). Matches the sidebar's own gate on these
  // rows (layout/index.jsx). Only grants-only custom-role users are gated —
  // tenant-wide admins and any account user keep access (their role authorizes
  // the API); a grants-only user lacking the grant sees the tab disabled (not
  // hidden) with a request-access tooltip.
  const grantsOnlyUser = isGrantsOnlyUser();
  const canAccessEvents = !grantsOnlyUser || hasPermission('events', 'Read');
  // Also accepts a grant bound to one of the page's scoped accounts — the
  // sidebar's own gate on this row (layout/index.jsx) already does, via
  // hasGrantOnAccount; this tab's check had drifted to the bare grant alone.
  // The page can land with no accountIds at all (an all-accounts view, whose
  // query itself narrows to the accessible accounts) — there having a grant on
  // ANY account is the right question, not a specific one.
  const scopedAccountIds = String(router.query.accountIds ?? '')
    .split(',')
    .filter(Boolean);
  const canAccessInvestigations =
    !grantsOnlyUser ||
    hasPermission('ai_conversations', 'Read') ||
    (scopedAccountIds.length > 0
      ? scopedAccountIds.some((accountId) => hasGrantOnAccount('ai_conversations', 'Read', accountId))
      : hasAnyAccountScopedGrant('ai_conversations', 'Read'));
  const canAccessKg = !grantsOnlyUser || hasPermission('kg', 'Read');

  // The Incidents tab follows the tenant's INCIDENT_RECORD flag.
  // null until the flag is known, so the Triage Inbox waits instead of loading unfolded first.
  const [incidentsEnabled, setIncidentsEnabled] = useState(null);
  useEffect(() => {
    let active = true;
    hasFeatureAccess('INCIDENT_RECORD')
      .then((enabled) => active && setIncidentsEnabled(Boolean(enabled)))
      .catch(() => active && setIncidentsEnabled(false));
    return () => {
      active = false;
    };
  }, []);
  const eventTabs = useMemo(
    () => ({
      ...filterOptions[0],
      tabOptions: filterOptions[0].tabOptions.filter((t) => t.fragment !== 'incidents' || incidentsEnabled),
    }),
    [incidentsEnabled]
  );

  const anchorFilterOptions = useMemo(
    () =>
      filterOptions.map(({ tabOptions: _tabOptions, ...rest }) => {
        const disabled =
          ((rest.value === 0 || rest.value === 2 || rest.value === 4) && !canAccessEvents) ||
          (rest.value === 1 && !canAccessInvestigations) ||
          (rest.value === 3 && !canAccessKg);
        const requiredPermission = rest.value === 1 ? 'ai_conversations:Read' : rest.value === 3 ? 'kg:Read' : 'events:Read';
        return { ...rest, disabled, disabledTooltip: disabled ? missingPermissionMessage(requiredPermission) : undefined };
      }),
    [canAccessEvents, canAccessInvestigations, canAccessKg]
  );

  // Drill-down from a summary widget: open the flat Events list filtered by the
  // widget's metric. The Events table (KubernetesEvents) reads eventPriority /
  // status / nbStatus / issueType from router.query on mount.
  const applyWidgetFilter = (query) => {
    // The summary cards are UNSCOPED, whole-window KPIs. The Events table, by
    // contrast, restores sticky scoping filters (account / namespace / source /
    // subject type) from localStorage + the URL — so a leftover filter from an
    // earlier visit silently narrows the drill-down and the count comes up short
    // of the card (e.g. card shows 148 High Severity, list shows 137). Clicking
    // a KPI is an explicit "show me this metric's population" action, so reset
    // the persisted Events filters first; combined with the clean URL push below
    // (only the widget's own filter), the list then matches the card exactly.
    clearPersistedFilters(getTroubleshootEventsFilterStorageKey(getCurrentTenant()?.id));

    // Pin the clicked widget's own window onto the drill-down. The briefing
    // sends the window it counted over (it has a range picker of its own, so a
    // frozen 24h would land the list on a different population than the number
    // that was clicked); anything without one falls back to the frozen summary
    // window. Either way start_time/end_time take precedence over
    // KubernetesEvents' own default and over persisted ranges (just cleared),
    // so the list window matches the widget.
    // Carry over the briefing's own account scope. The briefing aggregates are
    // scoped by accountIds in the URL (see BriefingFilters/useBriefingData),
    // but the widget's own `query` never carries it — so without this the
    // clean push below drops the filter and the drill-down counts every
    // account instead of the one the tile was scoped to.
    const rangedQuery = {
      ...query,
      accountIds: query.accountIds ?? router.query.accountIds,
      start_time: query.start_time ?? String(summaryRange.startDate.getTime()),
      end_time: query.end_time ?? String(summaryRange.endDate.getTime()),
    };

    // Write the filter into the URL BEFORE switching to the Events tab and
    // bumping the remount key. KubernetesEvents seeds its filters from
    // router.query only at mount and never re-syncs them. Setting state first
    // remounts the table synchronously while router.push is async, so the
    // first click mounted against the stale (empty) query and applied nothing
    // — only the second click, after the query had landed, "worked". Deferring
    // the state updates until the push resolves removes that race.
    router.push({ pathname: '/troubleshoot', query: rangedQuery, hash: 'all-events/all' }, undefined, { shallow: true }).then(() => {
      setSelectedTab(0);
      setSelectedSubTab(1); // 'all' — the flat Events sub-tab
      setWidgetNonce((n) => n + 1);
    });
  };

  // Re-derive tab + sub-tab from the URL hash on every navigation — mount,
  // browser back/forward, or any in-app link that changes the hash while this
  // page stays mounted. Deliberately reactive (not mount-only): AnchorComponent
  // never sees this page's tabOptions (see anchorFilterOptions above), so its
  // own onChangeFilter callback can only ever report subVal=0 and fires a
  // render late — wiring state through it clobbered the sub-tab back to 0 on
  // every top-level transition, e.g. hitting Back after drilling into a
  // sub-tab. Resolving the full parent/child hash here instead, on every
  // change, keeps this the single source of truth for both values.
  useEffect(() => {
    // Rewrite the URL to the canonical `parent/child` hash whenever we fall
    // back to a default sub-tab, so the address bar always matches what's
    // actually rendered (a refresh, or a copied/shared link, reproduces the
    // same view). Declared inside the effect so it isn't a stale-closure
    // dependency concern.
    const replaceHash = (hash) => {
      router.replace({ pathname: router.pathname, query: router.query, hash }, undefined, { shallow: true });
    };

    const hash = router.asPath.split('#')[1];
    if (!hash) {
      setSelectedTab(0);
      setSelectedSubTab(0);
      return;
    }
    const decoded = decodeURIComponent(hash);
    const [fragment, subFragment] = decoded.split('/');

    // Unknown top-level fragment (stale/typo'd link) — fall back to All Events
    // (never gated) and canonicalize the URL.
    const parent = filterOptions.find((option) => option.fragment === fragment);
    if (!parent) {
      setSelectedTab(0);
      setSelectedSubTab(0);
      replaceHash(`${filterOptions[0].fragment}/${filterOptions[0].tabOptions[0].fragment}`);
      return;
    }
    // A permission-gated tab (a bookmarked/deep-linked #investigations or #kg
    // the user can't access) still highlights and settles here — its content
    // area renders a permission-denied placeholder below instead, so the real
    // section (and its API calls) never mounts, rather than this effect
    // silently bouncing the user to All Events.
    setSelectedTab(parent.value);

    // Resolve the sub-tab from subFragment when present (a top-level-only hash,
    // e.g. a pill click, never appends one). Either way — missing or an unknown
    // fragment (stale/typo'd link) — fall back to that parent's first sub-tab
    // rather than leaving a numerically-coincidental leftover value from
    // whichever tab was active before (selectedSubTab is shared across
    // parents), and canonicalize the URL to match.
    const subTab = subFragment ? (parent.tabOptions || []).find((tab) => tab.fragment === subFragment) : null;
    if (subTab) {
      setSelectedSubTab(subTab.value);
    } else {
      setSelectedSubTab(0);
      if (!!subFragment && parent.tabOptions?.[0]) {
        replaceHash(`${parent.fragment}/${parent.tabOptions[0].fragment}`);
      }
    }
  }, [router.asPath]);

  // The active top-level tab's disabled entry (if any) -- see anchorFilterOptions above.
  const blockedTab = anchorFilterOptions.find((opt) => opt.value === selectedTab && opt.disabled);

  return (
    <>
      {/* onChangeFilter deliberately omitted — AnchorComponent only owns the
          top-level pill highlight here (see anchorFilterOptions above), so
          its callback can't resolve the sub-tab; the effect above is the
          single source of truth for both selectedTab and selectedSubTab. */}
      <AnchorComponent manageRoute={true} filterOptions={anchorFilterOptions} />

      {selectedTab === 0 && blockedTab && <PermissionDeniedContent message={blockedTab.disabledTooltip} />}
      {selectedTab === 0 && !blockedTab && (
        <div style={{ margin: '0px var(--ds-space-6)' }}>
          {(selectedSubTab <= 3 || selectedSubTab === 6) && (
            <Box sx={{ display: 'flex', justifyContent: 'flex-end', marginTop: 'var(--ds-space-4)' }}>
              <BriefingFilters />
            </Box>
          )}
          <NubiBriefing onDrillDown={applyWidgetFilter} />
          <Box id='troubleshoot-event-tabs' sx={{ marginBottom: 'var(--ds-space-2)' }}>
            <Tabs
              value={selectedSubTab}
              onChange={setSelectedSubTab}
              options={eventTabs}
              variant='secondary'
              smallSize={true}
              ariaLabel='Event grouping options'
            />
          </Box>
          <ErrorBoundary key={`${selectedSubTab}-${widgetNonce}-${scopeKey}`}>
            {selectedSubTab === 0 && (
              <KubernetesGroupedEventsTable
                isTroubleshootPage={true}
                hideScopeFilters
                groupEventType='fingerprint'
                foldIncidents={incidentsEnabled}
              />
            )}
            {selectedSubTab === 1 && <KubernetesEventsTable isTroubleshootPage={true} hideScopeFilters />}
            {selectedSubTab === 2 && <KubernetesGroupedEventsTable isTroubleshootPage={true} hideScopeFilters groupEventType='event_type' />}
            {selectedSubTab === 3 && <KubernetesGroupedEventsTable isTroubleshootPage={true} hideScopeFilters groupEventType='app' />}
            {selectedSubTab === 4 && <TriageRulesManager />}
            {selectedSubTab === 5 && <ThresholdSuggestionsManager />}
            {selectedSubTab === 6 && incidentsEnabled && <IncidentsTab />}
          </ErrorBoundary>
        </div>
      )}

      {selectedTab === 1 && blockedTab && <PermissionDeniedContent message={blockedTab.disabledTooltip} />}
      {selectedTab === 1 && !blockedTab && (
        <div style={{ margin: '0px var(--ds-space-6)' }}>
          <Box sx={{ marginTop: 'var(--ds-space-4)' }}>
            <TroubleshootSummary tab={selectedSubTab === 1 ? 'manual' : 'auto'} range={summaryRange} />
          </Box>
          <Box sx={{ marginBottom: 'var(--ds-space-2)' }}>
            <Tabs value={selectedSubTab} smallSize={true} onChange={setSelectedSubTab} options={filterOptions[1]} />
          </Box>
          <ErrorBoundary key={selectedSubTab}>
            {selectedSubTab === 0 && <AutoInvestigated />}
            {selectedSubTab === 1 && <ManualInvestigated />}
          </ErrorBoundary>
        </div>
      )}

      {/* Event Resolutions owns its whole pane (a ListingLayout of its own), so
          it renders like Analytics — top+horizontal margin, no briefing/sub-tab
          strip above it. It reads the account scope from router.query itself, so
          a plain ErrorBoundary (no scope remount key) is enough. */}
      {selectedTab === 2 && blockedTab && <PermissionDeniedContent message={blockedTab.disabledTooltip} />}
      {selectedTab === 2 && !blockedTab && (
        <div style={{ margin: 'var(--ds-space-4) var(--ds-space-6) 0' }}>
          <ErrorBoundary>
            <EventResolutions />
          </ErrorBoundary>
        </div>
      )}

      {selectedTab === 3 && blockedTab && <PermissionDeniedContent message={blockedTab.disabledTooltip} />}
      {selectedTab === 3 && !blockedTab && (
        <div style={{ margin: 'var(--ds-space-4)' }}>
          <ErrorBoundary>
            <KnowledgeGraphServiceMapWrapper />
          </ErrorBoundary>
        </div>
      )}

      {/* Analytics drills back into All Events via applyWidgetFilter, which
          switches selectedTab itself — so a click here leaves this pane for the
          events list, exactly as the briefing's tiles do. */}
      {selectedTab === 4 && blockedTab && <PermissionDeniedContent message={blockedTab.disabledTooltip} />}
      {selectedTab === 4 && !blockedTab && (
        <div style={{ margin: 'var(--ds-space-4) var(--ds-space-6) 0' }}>
          {/* The whole Analytics pane sits in one white panel (ds/Card — the same
              white surface ListingLayout gives the other tabs) so it reads as a
              single bounded surface instead of sections floating on the app's
              grey. The account/range controls (`filters`) render on the Overview
              heading row inside the panel — same controls the All Events tab
              carries; without them this pane offered no way to change the window. */}
          <Card sx={{ mt: 0 }}>
            <ErrorBoundary>
              <TroubleshootAnalytics onDrillDown={applyWidgetFilter} filters={<BriefingFilters />} />
            </ErrorBoundary>
          </Card>
        </div>
      )}
    </>
  );
};

export default TroubleshootPage;
