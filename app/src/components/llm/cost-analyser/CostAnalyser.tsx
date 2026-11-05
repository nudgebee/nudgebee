/**
 * CostAnalyser — entry component for the AI Cost Analyser.
 *
 * Mounted as a tab inside the Ask-Nubi Settings modal (SettingsModal.jsx). Owns
 * the global filter state (spec §10) and the sub-screen navigation. Real cost
 * data comes from the five `ai_*` gateway actions via `useCostData`
 * (api-server/nudgebee-ai-cost-analyser-ui-api-contract.md). A handful of widgets
 * the backend can't yet back — cost-over-time, calls-over-time, per-model trend
 * sparklines, "cost by assistant", "compared to similar runs" — keep rendering on
 * mock fixtures and are tagged "sample data" so the gap is explicit.
 */
import * as React from 'react';
import { useRouter } from 'next/router';
import dayjs from 'dayjs';
import { Box, CircularProgress } from '@mui/material';
import DashboardOutlinedIcon from '@mui/icons-material/DashboardOutlined';
import ForumOutlinedIcon from '@mui/icons-material/ForumOutlined';
import AutoAwesomeOutlinedIcon from '@mui/icons-material/AutoAwesomeOutlined';
import SmartToyOutlinedIcon from '@mui/icons-material/SmartToyOutlined';
import HandymanOutlinedIcon from '@mui/icons-material/HandymanOutlined';
import PeopleAltOutlinedIcon from '@mui/icons-material/PeopleAltOutlined';
import RateReviewOutlinedIcon from '@mui/icons-material/RateReviewOutlined';
import AccountBalanceWalletOutlinedIcon from '@mui/icons-material/AccountBalanceWalletOutlined';
import CustomTabs from '@shared/navigation/Tabs';
import { Banner } from '@ui/Banner';
import { Modal } from '@ui/Modal';
import FilterBar from './FilterBar';
import { analyserTabUrl } from './format';
import OverviewView from './views/OverviewView';
import ConversationsView from './views/ConversationsView';
import ConversationDetailView from './views/ConversationDetailView';
import ModelsView from './views/ModelsView';
import AgentsView from './views/AgentsView';
import ToolsView from './views/ToolsView';
import UsersView from './views/UsersView';
import CostReportView from './views/CostReportView';
import CostReportTabDisabled from './views/CostReportTabDisabled';
import { hasFeatureAccess, isTenantWideRole } from '@lib/auth';
import CritiqueAnalyser from '@components/llm/critique-analyser/CritiqueAnalyser';
import { rowToRun } from './adapt';
import { useConversationTree, useCostData } from './useCostData';
import type { CostFilters } from './types';

interface CostAnalyserProps {
  /** The selected account; scopes every API call (empty = all accessible accounts). */
  accountId?: string;
}

const DAY_MS = 86_400_000;
const iso = (ms: number) => new Date(ms).toISOString().slice(0, 10);

/** "Oct 19 – Oct 25" (or "Oct 19" for a single day) for the way-back button. */
const fmtRangeLabel = (startDate: string, endDate: string) =>
  startDate === endDate ? dayjs(startDate).format('MMM D') : `${dayjs(startDate).format('MMM D')} – ${dayjs(endDate).format('MMM D')}`;

/** "Today" anchor for the date presets — the real current date. */
function anchorToday(): string {
  return iso(Date.now());
}

// Default window: last 7 days, so data shows without the user widening the range first.
function defaultFilters(): CostFilters {
  return {
    startDate: iso(Date.now() - 6 * DAY_MS),
    endDate: anchorToday(),
    granularity: 'day',
    triggerTypes: [],
    assistants: [],
    templates: [],
    sources: [],
    models: [],
    providers: [],
    agents: [],
    statuses: [],
    userId: '',
    minCost: null,
    maxCost: null,
    anomaliesOnly: false,
    modelMatchMode: 'any',
  };
}

type TabId = 'overview' | 'conversations' | 'models' | 'agents' | 'tools' | 'users' | 'cost-report' | 'critiques';

const VALID_TAB_IDS: TabId[] = ['overview', 'conversations', 'models', 'agents', 'tools', 'users', 'cost-report', 'critiques'];

export function CostAnalyser({ accountId }: CostAnalyserProps) {
  const router = useRouter();
  const [filters, setFilters] = React.useState<CostFilters>(() => defaultFilters());
  const [tab, setTab] = React.useState<TabId>('overview');
  // The open conversation: its session id + its own account (the tree endpoint
  // needs a concrete account_id, which the "all accounts" list scope lacks).
  const [selected, setSelected] = React.useState<{
    sessionId: string;
    /** The conversation's own id; when set it alone identifies the conversation. */
    conversationId?: string;
    accountId?: string;
    agentId?: string;
    initialTab?: 'subtasks' | 'optimize';
    autoRunOptimize?: boolean;
  } | null>(null);
  // Account scope picked in the filter bar ('' = all accounts the tenant can read).
  const [selectedAccountId, setSelectedAccountId] = React.useState<string>('');
  // Bumped whenever the date range is set programmatically — a cost-over-time bar
  // click, or Reset. The filter bar keys its date picker on this so the picker
  // re-derives its trigger label from the new range instead of keeping a stale
  // one ("Current Week", or the custom range Reset just cleared) — the picker
  // only seeds from props on mount. A click on the picker's own shortcuts leaves
  // this untouched, so their labels stay put.
  const [dateResetNonce, setDateResetNonce] = React.useState(0);
  // The range a cost-over-time bar click drilled in from, so the chart can offer
  // a way back to it. Stays on the first range across repeated drills; cleared
  // once the range is changed any other way (picker, Reset).
  const [drillBase, setDrillBase] = React.useState<{ startDate: string; endDate: string } | null>(null);
  // hasAiCostReportAccess mirrors the same AI_COST_REPORT flag the daily Slack
  // digest cron checks per tenant (llm-server's RunAiCostDailyDigest) — it
  // gates the *data* (the real CostReportView), not the tab's visibility. The
  // tab itself stays visible to every tenant-wide-role user regardless of the
  // flag (see showCostReportTab below) so an admin who hasn't enabled the
  // feature yet can discover it and learn how, instead of it silently not
  // existing.
  const [hasAiCostReportAccess, setHasAiCostReportAccess] = React.useState(false);
  React.useEffect(() => {
    let cancelled = false;
    hasFeatureAccess('AI_COST_REPORT').then((res) => {
      if (!cancelled) setHasAiCostReportAccess(Boolean(res));
    });
    return () => {
      cancelled = true;
    };
  }, []);

  // Same audience as before the flag existed on this tab: even with
  // AI_COST_REPORT on, only tenant-wide roles can see the Cost Report tab, so
  // showing the "how to enable" teaser to anyone else would advertise a tab
  // they could never actually use.
  const showCostReportTab = isTenantWideRole();
  const canViewCostReportTab = hasAiCostReportAccess && showCostReportTab;

  // The Cost Report tab's "as of" date is deliberately its own state, not part
  // of the shared `filters` — that object also drives every other tab's date
  // range via FilterBar, and routing the Cost Report date picker through it
  // would silently move Overview/Conversations/etc.'s range whenever someone
  // picked a date on the Cost Report tab.
  const [costReportReferenceDate, setCostReportReferenceDate] = React.useState<string>(() => anchorToday());

  // Deep-link support: a URL like #llm-analyser/cost-report (e.g. the Slack
  // digest's "View in Cost Analyser" link) should land directly on that
  // sub-tab instead of always defaulting to Overview. Consumed once the
  // router is ready; after that, tab switches are driven by clicking
  // CustomTabs, not the URL — mirrors the outer Optimise page's own
  // fragment/subFragment handling for its "Auto Optimize" sub-tabs. The Cost
  // Report tab is itself role gated (see showCostReportTab), so a deep link to
  // it must not bypass that — showCostReportTab is a dependency here so that
  // this effect re-runs and honors a link that arrived before the router was
  // ready. Landing here with the flag still off is fine — the tab renders
  // the "how to enable" teaser rather than data.
  React.useEffect(() => {
    if (!router.isReady) return;
    const hash = router.asPath.split('#')[1];
    if (!hash) return;
    const [, subFragment] = hash.split('/');
    if (!subFragment || !VALID_TAB_IDS.includes(subFragment as TabId)) return;
    if (subFragment === 'cost-report' && !showCostReportTab) return;
    setTab(subFragment as TabId);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [router.isReady, showCostReportTab]);

  // Pin the report to an exact date via ?asOf=YYYY-MM-DD (e.g. the Slack
  // digest's "View in Cost Analyser" link) instead of defaulting to today.
  // Without this, the Cost Report tab shows live/partial-day numbers that can
  // differ from what the digest just reported — the digest always reports
  // on the last fully-completed day, never today's still-in-progress total.
  // Scoped to costReportReferenceDate only — see the note above on why this
  // must not touch the shared `filters`.
  React.useEffect(() => {
    if (!router.isReady) return;
    const asOf = router.query.asOf;
    if (typeof asOf === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(asOf)) {
      setCostReportReferenceDate(asOf);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [router.isReady]);

  const effectiveAccountId = selectedAccountId || accountId;

  const patch = (p: Partial<CostFilters>) => setFilters((f) => ({ ...f, ...p }));
  // A range picked from the filter bar is the user's own choice, so there is no
  // drill-in left to go back from.
  const patchFromFilterBar = (p: Partial<CostFilters>) => {
    if ('startDate' in p || 'endDate' in p) setDrillBase(null);
    patch(p);
  };
  const reset = () => {
    setDrillBase(null);
    setFilters(defaultFilters());
    setSelectedAccountId('');
    // Every other control is driven by `filters`, so it clears with the state
    // above; the date picker owns its trigger label internally and only seeds
    // from props on mount, so it needs the remount to stop showing the range
    // Reset just discarded.
    setDateResetNonce((n) => n + 1);
  };

  // Fetches are keyed on the active tab — the Conversations tab pages the list
  // itself (server-side), so the shared window (which only backs Overview's
  // "recent runs" table) isn't fetched while that tab is open.
  const { loading, error, usageFilters, metrics, prevTotals, conversations, listCap } = useCostData(effectiveAccountId, filters, tab);

  // Adapt the API rows into the UI's Run shape (already cost-desc from the list call).
  const runs = React.useMemo(() => (conversations?.rows ?? []).map(rowToRun), [conversations]);

  // account_id → name, reused from the already-fetched filter options (no extra
  // query). Lets the conversation list label each row with its account.
  const accountNameById = React.useMemo<Record<string, string>>(
    () => Object.fromEntries((usageFilters?.accounts ?? []).map((a) => [a.id, a.name])),
    [usageFilters]
  );

  // Detail tree is scoped to the opened conversation's own account.
  const detailAccountId = selected?.accountId || effectiveAccountId;
  const detail = useConversationTree(detailAccountId, selected?.sessionId ?? null, selected?.conversationId);

  // `acct` comes straight from the clicked row; the `runs` lookup is the fallback
  // for callers that don't carry it.
  const findRun = (sessionId: string, conversationId?: string) =>
    conversationId ? runs.find((r) => r.conversationId === conversationId) : runs.find((r) => (r.sessionId ?? r.runId) === sessionId);
  const openRun = (sessionId: string, acct?: string, conversationId?: string) => {
    const row = findRun(sessionId, conversationId);
    setSelected({ sessionId, accountId: acct ?? row?.accountId, conversationId: conversationId ?? row?.conversationId });
  };
  // "Analyse" — open straight on the Optimize tab and analyze (cached or fresh).
  const openAnalyse = (sessionId: string, acct?: string, conversationId?: string) => {
    const row = findRun(sessionId, conversationId);
    setSelected({
      sessionId,
      accountId: acct ?? row?.accountId,
      conversationId: conversationId ?? row?.conversationId,
      initialTab: 'optimize',
      autoRunOptimize: true,
    });
  };
  // Cross-link from the Agents tab: the session + account come from the agent row
  // (the conversation isn't necessarily in the loaded list page). agentId, when
  // given, focuses the detail on that specific agent invocation.
  const openRunDirect = (sessionId: string, acct?: string, agentId?: string, conversationId?: string) =>
    setSelected({ sessionId, accountId: acct, agentId, conversationId });
  const closeRun = () => setSelected(null);
  // Drill-in from the Users tab: scope the whole report to this user and jump to
  // their conversations. The active scope shows as the User pill in the filter bar.
  const openUser = (userId: string) => {
    patch({ userId });
    setTab('conversations');
    // The tab strip only writes the address when its own link is clicked. Switching here in code
    // left it on #llm-analyser/users, so a refresh or a shared link landed back on Users.
    router.push(analyserTabUrl(router.asPath, 'conversations'), undefined, { shallow: true, scroll: false });
  };

  // Pass MUI icons as component references (not JSX elements) so SafeIcon
  // renders them with the `.tab-icon` class — this routes them through
  // CustomTabs' built-in icon styling (idle grey, selected color change),
  // matching how every other CustomTabs usage feeds in its icons.
  // fragment mirrors value on every entry — CustomTabs' `behavior='router'`
  // mode uses it to build the URL hash (#llm-analyser/{fragment}) so the tab
  // strip actually navigates instead of only updating local state (that's
  // also what the deep-link effect above reads back on load).
  const tabOptions = [
    { value: 'overview', fragment: 'overview', text: 'Overview', icon: DashboardOutlinedIcon, iconSize: 16 },
    { value: 'conversations', fragment: 'conversations', text: 'Conversations', icon: ForumOutlinedIcon, iconSize: 16 },
    { value: 'models', fragment: 'models', text: 'Models', icon: AutoAwesomeOutlinedIcon, iconSize: 16 },
    { value: 'agents', fragment: 'agents', text: 'Agents', icon: SmartToyOutlinedIcon, iconSize: 16 },
    { value: 'tools', fragment: 'tools', text: 'Tools', icon: HandymanOutlinedIcon, iconSize: 16 },
    { value: 'users', fragment: 'users', text: 'Users', icon: PeopleAltOutlinedIcon, iconSize: 16 },
    showCostReportTab && {
      value: 'cost-report',
      fragment: 'cost-report',
      text: 'Cost Report',
      icon: AccountBalanceWalletOutlinedIcon,
      iconSize: 16,
    },
    { value: 'critiques', fragment: 'critiques', text: 'Critiques', icon: RateReviewOutlinedIcon, iconSize: 16 },
  ].filter(Boolean);

  return (
    <Box id='cost-analyser-root' sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-4)', pb: 'var(--ds-space-5)' }}>
      <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)', flexWrap: 'wrap' }}>
        <CustomTabs
          options={{ tabOptions, fragment: 'llm-analyser' }}
          value={tab}
          onChange={(next: string) => setTab(next as TabId)}
          behavior='router'
          ariaLabel='Cost Analyser screens'
        />
      </Box>

      {/* Hidden for Critiques (own cross-tenant filter bar, no account concept) and
          Cost Report (an account-level daily/MTD/prev-month rollup with no per-dimension
          breakdown — every filter here would silently no-op). */}
      {tab !== 'critiques' && tab !== 'cost-report' && (
        <FilterBar
          filters={filters}
          onChange={patchFromFilterBar}
          onReset={reset}
          options={usageFilters}
          accountId={selectedAccountId}
          onAccountChange={setSelectedAccountId}
          dateResetNonce={dateResetNonce}
          // The Agents tab owns local include/exclude agent controls (with a curated
          // default exclude), so the shared Agent filter would be a redundant, no-op
          // third control there — hide it and let that tab's own filters stand.
          showAgents={tab !== 'agents'}
          // The Users tab IS the per-user breakdown — filtering it down to one user
          // would collapse the leaderboard to a single row. Hide it rather than leave
          // it visibly inert (#35797).
          showUser={tab !== 'users'}
          // Only Overview and Models read `metrics` (METRICS_TABS in useCostData.ts),
          // whose time_series is what the granularity toggle drives — it's a dead
          // control everywhere else (Conversations, Agents, Tools, Users).
          showGranularity={tab === 'overview' || tab === 'models'}
        />
      )}

      {/* Agents, Tools, Users, Critiques fetch their own data, outside the shared metrics/list gate. */}
      {tab === 'critiques' ? (
        <CritiqueAnalyser />
      ) : tab === 'agents' ? (
        <AgentsView accountId={effectiveAccountId} filters={filters} agentOptions={usageFilters?.agents ?? []} onSelectRun={openRunDirect} />
      ) : tab === 'tools' ? (
        <ToolsView accountId={effectiveAccountId} filters={filters} onSelectRun={openRunDirect} />
      ) : tab === 'users' ? (
        <UsersView accountId={effectiveAccountId} filters={filters} userOptions={usageFilters?.users ?? []} onSelectUser={openUser} />
      ) : tab === 'cost-report' ? (
        canViewCostReportTab ? (
          <CostReportView
            accountId={effectiveAccountId}
            onAccountChange={setSelectedAccountId}
            accountOptions={usageFilters?.accounts ?? []}
            referenceDate={costReportReferenceDate}
            onReferenceDateChange={setCostReportReferenceDate}
          />
        ) : (
          <CostReportTabDisabled />
        )
      ) : (
        <>
          {error && <Banner tone='critical' title='Could not load cost data' message={error} />}

          {!error && (
            <>
              {/* Overview & Models are chart-heavy, so they keep the centered
                  spinner. Conversations owns a CustomTable2, so it renders its
                  own skeleton via the loading flag — no separate spinner. */}
              {tab === 'overview' &&
                (loading ? (
                  <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', minHeight: 240 }}>
                    <CircularProgress size={28} />
                  </Box>
                ) : (
                  <OverviewView
                    metrics={metrics}
                    prevTotals={prevTotals}
                    runs={runs}
                    filters={filters}
                    onSelectRun={openRun}
                    onAnalyse={openAnalyse}
                    accountNameById={accountNameById}
                    onSelectModel={(model) => patch({ models: [model] })}
                    onSelectSource={(source) => patch({ sources: [source] })}
                    onSelectPeriod={(startDate, endDate) => {
                      setDrillBase((base) => base ?? { startDate: filters.startDate, endDate: filters.endDate });
                      patch({ startDate, endDate });
                      setDateResetNonce((n) => n + 1);
                    }}
                    periodReset={
                      drillBase
                        ? {
                            label: `Back to ${fmtRangeLabel(drillBase.startDate, drillBase.endDate)}`,
                            onReset: () => {
                              patch(drillBase);
                              setDrillBase(null);
                              setDateResetNonce((n) => n + 1);
                            },
                          }
                        : undefined
                    }
                  />
                ))}
              {tab === 'conversations' && (
                <ConversationsView
                  accountId={effectiveAccountId}
                  filters={filters}
                  listCap={listCap}
                  accountNameById={accountNameById}
                  onSelectRun={openRun}
                  onAnalyse={openAnalyse}
                />
              )}
              {tab === 'models' &&
                (loading ? (
                  <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', minHeight: 240 }}>
                    <CircularProgress size={28} />
                  </Box>
                ) : (
                  <ModelsView metrics={metrics} filters={filters} />
                ))}
            </>
          )}
        </>
      )}

      {/* Conversation detail opens in a popup (DS Modal) rather than replacing the list. */}
      <Modal open={!!selected} handleClose={closeRun} width='lg' maxHeight='90vh' title='Conversation details'>
        <ConversationDetailView
          run={detail.run}
          loading={detail.loading}
          error={detail.error}
          usage={detail.usage}
          sessionId={selected?.sessionId}
          conversationId={selected?.conversationId}
          accountId={detailAccountId}
          initialAgentId={selected?.agentId}
          initialTab={selected?.initialTab}
          autoRunOptimize={selected?.autoRunOptimize}
          onBack={closeRun}
          hideBackBar
        />
      </Modal>
    </Box>
  );
}

export default CostAnalyser;
