import * as React from 'react';
import { AI_TOOLS_MODULES } from '@components/llm/admin/aiToolsModules';
import { useState, useMemo, useEffect, useRef } from 'react';
import { useTenantBranding, toAssistantLabel } from '@hooks/useTenantBranding';
import Box from '@mui/material/Box';
import { Button, Container, Typography, Menu, MenuItem, IconButton, Popover } from '@mui/material';
import { useRouter } from 'next/router';
import { logout } from '@lib/logout';
import Head from 'next/head';
import Link from 'next/link';
import { renderSlot } from '@lib/slots';
import { NAV_COUNTS_EVENT, navSections, userManagementFilters } from '@lib/authHooks';

// Internal Imports
import { LayoutHeaderActionSlot } from '@shared/layout/LayoutHeaderActionSlot';
import {
  getUserSession,
  withAuth,
  hasReadAccess,
  hasFeatureAccess,
  isGrantsOnlyUser,
  isUiFeatureEnabled,
  hasPermission,
  canOpenGatewayConfig,
  hasGrantOnAccount,
  hasAnyIntegrationGrant,
  missingPermissionMessage,
} from '@lib/auth';
import {
  homeIcon1,
  KubernetesClusterIcon,
  ticketsIcon1,
  troubleshootIcon1,
  AdminIcon,
  ProfileOutlineIcon,
  WhiteOptimizeIcon,
  WhiteGatewayIcon,
  WorkflowIconWhite,
  AllEventsIcon,
  SearchBlueIcon,
  ServiceMapsIcon,
  GroupedEventsIcon,
  AutomateBlue,
  dashboardIcon1,
  SummaryIconBlue,
  PlayCircleIcon,
  OptimizeSummaryIcon,
  DollarIcon,
  BillingIcon,
  RecommendationResolutionIcon,
  SecuritytoolsBlue,
  ToolIconBlue,
  LLMConsumptionIcon,
  IntegrationsIcon,
  CloudAccountIcon,
  VmIcon,
  TicketBlueIcon,
  UserIconOutline,
  User1,
  NotificationIcon1,
  ApplicationsIcon,
  SettingsIcon,
  AgentIcon,
} from '@assets';
import Header1 from '@shared/header/Header1';
import ErrorBoundary from '@shared/ErrorBoundary';
import Loader from '@shared/Loader';
import SafeIcon from '@shared/icons/SafeIcon';
import FirstLoginTour from '@components/onboarding/FirstLoginTour';
import PendingAgentInstallBanner, { PendingAgentInstallBannerHostContext } from '@components/integrations/PendingAgentInstallBanner';
import SectionFirstVisitTour from '@components/onboarding/SectionFirstVisitTour';
import Tooltip from '@ui/Tooltip';
import Chip from '@ui/Chip';
import { Divider } from '@ui/Divider';
import ApiTokens from '@shared/settings/ApiTokens';
import { tenantSwitcher } from '@lib/tenantSwitcherService';
import { useData } from '@context/DataContext';
import { useSetupGate, SETUP_ROUTE } from '@context/SetupGateContext';
import { createGetMenuItem, generateMenuItems } from './UserMenuItems';
import NubiBrainNav from './NubiBrainNav';
import { MAIN_RAIL_WIDTH } from './railWidths';
import { ds } from 'src/utils/colors';
import { isRenderedInIframe } from 'src/utils/common';

const COLLAPSED_WIDTH = MAIN_RAIL_WIDTH;

const FLYOUT_CLOSE_DELAY_MS = 150;
const NAV_ITEM_HIGHLIGHT_BG = `color-mix(in srgb, ${ds.background[100]} 10%, transparent)`;
const SIDEBAR_FLYOUT_BG = `color-mix(in srgb, var(--ds-sidebar-bg, var(--ds-brand-600)) 65%, ${ds.gray[700]})`;
const SIDEBAR_FLYOUT_TEXT = `color-mix(in srgb, ${ds.background[100]} 72%, transparent)`;
const NAV_ITEM_HOVER_BG = SIDEBAR_FLYOUT_BG;
const FLYOUT_ITEM_HOVER_BG = `color-mix(in srgb, ${ds.background[100]} 14%, transparent)`;
const FLYOUT_GROUP_TEXT = `color-mix(in srgb, ${ds.background[100]} 50%, transparent)`;
const FLYOUT_DIVIDER = `color-mix(in srgb, ${ds.background[100]} 12%, transparent)`;
const FLYOUT_ICON_PX = 20;

/**
 * Utility to calculate dynamic paths based on current route params.
 * Only executed on click now.
 */
const getDynamicPath = (path, router) => {
  // 1. Static paths that never accept params
  if (path === '/user-management' || path === '/tickets' || path === '/kubernetes') {
    return path;
  }

  // 2. EXPLICITLY HANDLE troubleshoot: Add tab=0, ignore accountId
  if (path === '/troubleshoot' || path === 'troubleshoot') {
    return `${path}#all-events`;
  }

  // 2b. Automations is tenant-level too — it has its own Account filter, so
  // seeding accountId from whatever page you clicked from would silently
  // pre-narrow the listing to one account.
  //
  // /vm is stripped for a stronger reason: it only ever renders a self-hosted
  // (cloud_provider = SelfHosted) account, so seeding the K8s or AWS account you
  // happened to be looking at would put an id in the URL the page then has to
  // throw away. It resolves its own account from the header dropdown instead.
  if (path === '/automation' || path === '/vm') {
    return path;
  }

  // Helper to get Account ID from various sources
  const getAccountId = () => {
    const { asPath, query } = router;
    const cloudAccountMatch = asPath.match(/\/cloud-account\/details\/([a-fA-F0-9-]+)/);
    const k8sMatch = asPath.match(/\/kubernetes\/details\/([a-fA-F0-9-]+)/);

    if (cloudAccountMatch) {
      return { id: cloudAccountMatch[1], type: 'aws' };
    }
    if (k8sMatch) {
      return { id: k8sMatch[1], type: 'k8s' };
    }
    if (query?.accountId) {
      return { id: query.accountId, type: null };
    }
    if (query?.KubernetesDetails) {
      return { id: query.KubernetesDetails, type: null };
    }
    return null;
  };

  const accountData = getAccountId();

  // 3. Special handling for optimize and home (requires type param sometimes)
  if (path === '/optimize' || path === '/home') {
    if (accountData?.id) {
      const typeParam = accountData.type ? `&type=${accountData.type}` : '';
      return `${path}?accountId=${accountData.id}${typeParam}`;
    }
    return path;
  }

  // 4. General handling for other paths: Append accountId if found
  if (accountData?.id) {
    return `${path}?accountId=${accountData.id}`;
  }

  return path;
};

/**
 * Resolves a nav entry's `path` to the URL to actually visit. Sub-items already
 * name their own hash tab (`/troubleshoot#investigations`), so they're taken as
 * written; hash-less paths go through getDynamicPath to pick up the default tab
 * and the in-scope accountId.
 */
const resolveNavPath = (path, router) => (path.includes('#') ? path : getDynamicPath(path, router));

/**
 * Navigating out of Troubleshoot's Knowledge Graph tab with next/router is
 * blocked by the heavy elkjs layout running inside it, so leave that tab with a
 * full document load instead — but only when the target is a genuinely
 * different page. A same-page target (another /troubleshoot hash, e.g. the
 * sidebar's own Investigations/Analytics/All Events sub-items) is a
 * hash-only URL: `location.assign` does a fragment navigation for those, not
 * a load, so the address bar updates but next/router (and the tab effect in
 * pages/troubleshoot/index.jsx keyed on router.asPath) never sees it, leaving
 * Knowledge Graph on screen until a second click (#38250). Those targets
 * already unmount Knowledge Graph via ordinary React state, so router.push is
 * safe for them.
 */
const navigateTo = (router, targetPath) => {
  const onKnowledgeGraphTab = router.pathname === '/troubleshoot' && typeof window !== 'undefined' && window.location.hash === '#kg';
  const leavingPage = targetPath.split('#')[0].split('?')[0] !== router.pathname;
  if (onKnowledgeGraphTab && leavingPage) {
    window.location.assign(targetPath);
    return;
  }
  router.push(targetPath);
};

/** True when the route currently rendered is the one this sub-item points at. A
 * sub-item with `activePaths` is active on exactly those routes. */
const isSubItemActive = (subPath, router, activePaths) => {
  if (activePaths) {
    return activePaths.includes(router.pathname);
  }
  const [base, hash] = subPath.split('#');
  if (!router.pathname.startsWith(base)) {
    return false;
  }
  if (!hash) {
    return true;
  }
  // Compare only the top-level hash segment — `#all-events/triage-rules` is
  // still the All Events sub-item.
  return (router.asPath.split('#')[1] || '').split('/')[0] === hash;
};

const SubNavFlyout = ({ item, anchorEl, onMouseEnter, onMouseLeave, onNavigate }) => {
  const router = useRouter();

  if (!item || !anchorEl) {
    return null;
  }

  return (
    <Popover
      id='sidenav-flyout'
      anchorEl={anchorEl}
      open
      onClose={onMouseLeave}
      anchorOrigin={{ vertical: 'top', horizontal: 'right' }}
      transformOrigin={{ vertical: 'top', horizontal: 'left' }}
      sx={{ pointerEvents: 'none' }}
      disableAutoFocus
      disableEnforceFocus
      disableRestoreFocus
      disableScrollLock
      slotProps={{ paper: { onMouseEnter, onMouseLeave, sx: styles.flyoutPaper } }}
    >
      {item.subItems.map((sub, i) => {
        const row = (
          <MenuItem
            id={sub.id}
            key={sub.text}
            component={Link}
            href={sub.path}
            aria-disabled={sub.disabled || undefined}
            selected={isSubItemActive(sub.path, router, sub.activePaths)}
            onClick={(e) => {
              e.preventDefault();
              onNavigate(resolveNavPath(sub.path, router));
            }}
            // Permission-gated sub-items stay navigable and read the same as any
            // other item -- see the matching comment on the rail button above.
            sx={styles.flyoutItem}
          >
            <Box component='span' className='flyout-item-icon' sx={styles.flyoutItemIcon}>
              <SafeIcon src={sub.icon} alt='' width={FLYOUT_ICON_PX} height={FLYOUT_ICON_PX} />
            </Box>
            {sub.text}
            {sub.count > 0 && (
              <Box component='span' sx={styles.flyoutItemCount}>
                <Chip size='xs' tone='warning' id={`${sub.id}-count`}>
                  {sub.count}
                </Chip>
              </Box>
            )}
          </MenuItem>
        );
        // No tooltip: a permission-gated sub-item is clickable, and its page
        // renders the permission-denied explanation itself once clicked.
        const entry = row;
        // A row whose `group` differs from the row above opens a new section:
        // a divider (except at the top) and the group's heading.
        if (!sub.group || sub.group === item.subItems[i - 1]?.group) {
          return entry;
        }
        return (
          <React.Fragment key={sub.text}>
            {i > 0 && <Divider color={FLYOUT_DIVIDER} sx={styles.flyoutDivider} />}
            <Typography sx={styles.flyoutGroupLabel}>{sub.group}</Typography>
            {entry}
          </React.Fragment>
        );
      })}
    </Popover>
  );
};

const SideDrawerButton = ({ item = {}, isFlyoutOpen = false, onHoverOpen, onHoverClose }) => {
  const router = useRouter();

  const isActive = useMemo(() => {
    if (item.path === '') {
      return false;
    }
    const currentPath = router.pathname === '/' ? '/' : router.pathname;
    const paths = item.activePaths ? [item.path, ...item.activePaths] : [item.path];
    return paths.some((p) => currentPath.startsWith(p));
  }, [router.pathname, item.path, item.activePaths]);

  // NOTE: destinationPath memoization removed. Logic moved to handleLinkClick.

  const handleLinkClick = (e) => {
    e.preventDefault();
    navigateTo(router, resolveNavPath(item.path, router));
  };

  const navButton = (
    <Button
      component={Link}
      href={item.path || '#'}
      onClick={handleLinkClick}
      onMouseEnter={(e) => onHoverOpen?.(item, e.currentTarget)}
      onMouseLeave={onHoverClose}
      className={isActive ? 'active-nav' : undefined}
      aria-label={item.text}
      aria-disabled={item.disabled || undefined}
      id={item?.id}
      sx={{
        ...styles.railButton,
        ...(isActive ? styles.activeButton : {}),
        ...(isFlyoutOpen ? styles.railButtonFlyoutOpen : {}),
        // Permission-gated items stay navigable and read the same as any other
        // item -- the destination page renders its own 403
        // (PermissionDeniedContent) for a module the caller actually lacks,
        // rather than this rail signaling it ahead of the click.
      }}
    >
      {isActive && <Box sx={styles.activeIndicator} />}

      <Box sx={styles.iconContainer}>
        <Box sx={styles.iconWrapper}>
          <SafeIcon src={item.icon} alt={item.text} fill style={{ objectFit: 'contain' }} />
        </Box>

        <Typography sx={styles.iconLabel}>{item.text}</Typography>
      </Box>
    </Button>
  );

  // No tooltip: a permission-gated item is clickable, and its page renders
  // the permission-denied explanation itself once clicked.
  return navButton;
};

const PageLayout = ({ children }) => {
  const router = useRouter();
  // A tenant with no cloud accounts is held on the Setup Center — see
  // SetupGateContext. Dimming the rail is the visible half; the redirect in
  // that provider is what actually enforces it.
  const { locked: navLocked, loading: gateLoading } = useSetupGate();
  // navLocked stays false while gateLoading, so a returning (unlocked) user
  // never sees a flash of locked nav — see SetupGateContext's own doc
  // comment. On /setup itself that assumption is backwards: arriving here
  // already means the tenant is almost certainly locked, so the rail should
  // assume locked while loading instead of briefly rendering unlocked.
  const railLocked = navLocked || (gateLoading && router.pathname === SETUP_ROUTE);

  // State
  const [anchorElUser, setAnchorElUser] = useState(null);
  const [openSwitchAccount, setOpenSwitchAccount] = useState(false);
  // Set by tenantSwitcher.open(name) — e.g. AccountGuard's resolved foreign
  // tenant — so the modal can pre-select it instead of the current tenant.
  const [switchAccountRecommendedTenant, setSwitchAccountRecommendedTenant] = useState(undefined);
  // Count of mounted tab strips that render the pending-agent reminder themselves.
  const [bannerClaims, setBannerClaims] = useState(0);
  const bannerHost = useMemo(
    () => ({
      claim: () => {
        setBannerClaims((n) => n + 1);
        return () => setBannerClaims((n) => n - 1);
      },
    }),
    []
  );
  const [openApiTokens, setOpenApiTokens] = useState(false);
  // Which nav item's sub-section flyout is open, and the rail button it hangs
  // off. One flyout for the whole rail, re-anchored per item.
  const [flyout, setFlyout] = useState(null);
  const flyoutCloseTimer = useRef(null);
  const userMenuCloseTimer = useRef(null);

  // Let any component (e.g. the cross-tenant AccountGuard) request the tenant
  // switcher open without prop-drilling. subscribe() returns its unsubscribe
  // fn, which becomes the effect cleanup.
  useEffect(() => {
    return tenantSwitcher.subscribe((recommendedTenantName) => {
      setSwitchAccountRecommendedTenant(recommendedTenantName);
      setOpenSwitchAccount(true);
    });
  }, []);

  // A pending close must not fire after unmount (or navigation away).
  useEffect(
    () => () => {
      clearTimeout(flyoutCloseTimer.current);
      clearTimeout(userMenuCloseTimer.current);
    },
    []
  );

  // Derived Values
  const session = getUserSession();
  const { selectedCluster } = useData();
  const {
    baseTitle,
    logoUrl: brandingLogoUrl,
    faviconUrl: brandingFaviconUrl,
    loading: brandingLoading,
    assistantName,
    nubiIconRailUrl,
  } = useTenantBranding();

  // Logo and favicon come from the branding config, with no house-brand fallback.
  // The `!brandingLoading` gates below hold both until the config resolves, so
  // these are only ever read with the final value; when the config resolves
  // without one, nothing renders rather than the Nudgebee asset. Every
  // theme.json — including branding/default — supplies both, so a configured
  // deployment always has a value here; a blank means the config genuinely has
  // none, and painting Nudgebee over that is how a partner's favicon silently
  // became the house one. Also no onError fallback, for the same reason: a
  // broken URL should surface, not swap to another brand.
  const logoSrc = brandingLogoUrl;
  const favicon = brandingFaviconUrl;

  const avatarSubMenu = useMemo(() => {
    return generateMenuItems(session?.hasMultipleTenantAccess || false, navLocked);
  }, [navLocked]);

  // LLM_ANALYSER is a per-tenant feature flag, not a UI_ENABLE_* deployment
  // toggle, so it can only be resolved client-side — same pattern as
  // optimise/index.jsx, which owns the tab this nav entry links to. Fails
  // closed until it resolves.
  const [llmAnalyserEnabled, setLlmAnalyserEnabled] = useState(false);
  useEffect(() => {
    hasFeatureAccess('LLM_ANALYSER')
      .then(setLlmAnalyserEnabled)
      .catch(() => setLlmAnalyserEnabled(false));
  }, []);

  // Sections an extension registers (navSections), shown when their feature flag
  // is on. A page change reuses counts read in the last minute; refreshNavCounts()
  // reads them again at once, so a count moves as soon as what it counts is acted on.
  const [extraSections, setExtraSections] = useState([]);
  const [countsAsked, setCountsAsked] = useState(0);
  const countsRead = useRef({ asked: -1, at: 0, bySection: {} });
  useEffect(() => {
    const onCounts = () => setCountsAsked((n) => n + 1);
    window.addEventListener(NAV_COUNTS_EVENT, onCounts);
    return () => window.removeEventListener(NAV_COUNTS_EVENT, onCounts);
  }, []);
  useEffect(() => {
    let cancelled = false;
    const read = countsRead.current;
    const reuse = read.asked === countsAsked && Date.now() - read.at < 60_000;
    if (!reuse) {
      countsRead.current = { asked: countsAsked, at: Date.now(), bySection: {} };
    }
    const bySection = countsRead.current.bySection;
    Promise.all(
      navSections().map(async (section) => {
        if (section.feature && !(await hasFeatureAccess(section.feature).catch(() => false))) {
          return null;
        }
        if (section.loadCounts && !bySection[section.id]) {
          // A failed read is not kept: the next page change asks again.
          bySection[section.id] = section.loadCounts().catch(() => {
            delete bySection[section.id];
            return {};
          });
        }
        const counts = section.loadCounts ? await bySection[section.id] : {};
        return { ...section, subItems: section.subItems.map((sub) => ({ ...sub, count: counts[sub.id] })) };
      })
    ).then((sections) => {
      if (cancelled) {
        return;
      }
      const next = sections.filter(Boolean);
      // Keep the same array when nothing changed, so the menu is not rebuilt on every page.
      const key = (list) => JSON.stringify(list.map((s) => [s.id, s.subItems.map((sub) => sub.count)]));
      setExtraSections((prev) => (key(prev) === key(next) ? prev : next));
    });
    return () => {
      cancelled = true;
    };
  }, [router.pathname, countsAsked]);

  const menuItems = useMemo(() => {
    const isAdmin = !!(session?.roles?.includes('tenant_admin') || session?.roles?.includes('account_admin'));
    const canReadAccount = hasReadAccess(selectedCluster?.value);
    // Each sub-item carries the module it actually reads. This used to be implicit
    // — the parent's single `recommendations` gate stood in for the whole section —
    // but the parent opens for `autooptimize` too, and without per-sub-item modules
    // that grant would light up Summary / Recommendations / Resolutions too, which
    // it does not entitle. The feature-flagged entry below is conditionally
    // INCLUDED rather than gated. LLM Analyser's surface spans
    // several `ai_*` sub-modules with no single right answer, and its `canReadAccount`
    // condition is already false for every grants-only user, so it declares none
    // rather than guess one and hide the tab from a legitimate holder.
    const optimizeSections = [
      {
        text: 'Spend',
        path: '/optimise#spend',
        id: 'sidenav-optimise-spend',
        modules: ['spend', 'recommendations'],
        icon: BillingIcon,
      },
      { text: 'Summary', path: '/optimise#summary', id: 'sidenav-optimise-summary', module: 'recommendations', icon: OptimizeSummaryIcon },
      {
        text: 'Cost',
        path: '/optimise#cost',
        id: 'sidenav-optimise-recommendations',
        module: 'recommendations',
        icon: DollarIcon,
      },
      {
        text: 'Configuration',
        path: '/optimise#configuration',
        id: 'sidenav-optimise-configuration',
        module: 'recommendations',
        icon: ToolIconBlue,
      },
      {
        text: 'Security',
        path: '/optimise#security',
        id: 'sidenav-optimise-security',
        module: 'recommendations',
        icon: SecuritytoolsBlue,
      },
      {
        text: 'Resolutions',
        path: '/optimise#resolutions',
        id: 'sidenav-optimise-resolutions',
        module: 'recommendations',
        icon: RecommendationResolutionIcon,
      },
      { text: 'Auto Optimize', path: '/optimise#auto-optimize', id: 'sidenav-optimise-auto-optimize', module: 'autooptimize', icon: AutomateBlue },
      ...(llmAnalyserEnabled && canReadAccount
        ? [{ text: 'LLM Analyser', path: '/optimise#llm-analyser', id: 'sidenav-optimise-cost-analyser', icon: LLMConsumptionIcon }]
        : []),
    ];

    // AI Gateway's sections (GROUPS in GatewayUsage.tsx). No `module`: every tenant role
    // reads its own gateway usage. Configure opens Admin → AI & Tools, so admins only.
    const aiGatewaySections = [
      { text: 'Connect', path: '/ai-gateway#connect', id: 'sidenav-ai-gateway-connect', icon: IntegrationsIcon },
      { text: 'Monitor', path: '/ai-gateway#monitor', id: 'sidenav-ai-gateway-monitor', icon: dashboardIcon1 },
      { text: 'Activity', path: '/ai-gateway#activity', id: 'sidenav-ai-gateway-activity', icon: SummaryIconBlue },
      { text: 'Governance', path: '/ai-gateway#governance', id: 'sidenav-ai-gateway-governance', icon: SecuritytoolsBlue },
      ...(canOpenGatewayConfig()
        ? [{ text: 'Configure', path: '/user-management#ai-tools/gateway', id: 'sidenav-ai-gateway-configure', icon: SettingsIcon }]
        : []),
    ];

    const items = [
      // Nubi sits above Home. /ask-nudgebee renders its own sub-nav (New chat,
      // Chats, AI & Tools) docked to this rail — see AskNudgebeeLayoutV2.
      {
        path: '/ask-nudgebee',
        icon: nubiIconRailUrl,
        text: toAssistantLabel(assistantName),
        id: 'nubi-sidenavbutton',
        module: 'ai_conversations',
      },
      {
        path: '/home',
        // /overview and /dashboards belong to no other rail item, so Home
        // lights up for them.
        activePaths: ['/overview', '/dashboards'],
        icon: homeIcon1,
        text: 'Home',
        id: 'home-sidenavbutton',
        // No parent-level `modules` gate: unlike Optimize's rows, this section's
        // rows don't share one module family — Dashboard List/Application
        // Grouping need none at all (see their comment below) — so a parent gate
        // would disable the whole flyout, and a disabled parent gets
        // pointerEvents:'none', for a grants-only user who happens to hold none
        // of insights/k8s/cloud even though the Dashboards rows stay reachable
        // for everyone. Per-sub-item gating below is what actually decides each
        // row, and the always-open Dashboards rows keep the parent open too.
        // Account Overview is the fleet-wide summary at /overview — one card per
        // connected account across every provider (K8s, AWS, Azure, GCP,
        // CloudFoundry, self-hosted VMs). It reads as a landing surface rather
        // than a per-account one, so it hangs off Home; Infra's own rows still
        // lead to each provider's page. `modules` (union, as Optimize does)
        // because the page draws on both the k8s and cloud modules — either
        // grant entitles something on it, and each section only renders the
        // accounts the backend actually returns.
        // Unlike the other flyouts, these rows span three pages, so `group` splits
        // them under the same Overview / Dashboards headings global search uses.
        subItems: [
          { text: 'Home', path: '/home', id: 'sidenav-home-home', module: 'insights', icon: homeIcon1, group: 'Overview' },
          {
            text: 'Account Overview',
            path: '/overview#overview',
            id: 'sidenav-home-account-overview',
            modules: ['k8s', 'cloud'],
            icon: KubernetesClusterIcon,
            group: 'Overview',
          },
          // Dashboards used to be its own rail item; folded in here to cut down
          // the number of top-level icons. No `module`: a dashboard panel may
          // query any connected account, so the page itself gates on nothing —
          // each panel's query is authorised per account by the backend it reads.
          { text: 'Dashboard List', path: '/dashboards#list', id: 'sidenav-dashboards-list', icon: dashboardIcon1, group: 'Dashboards' },
          {
            text: 'Application Grouping',
            path: '/dashboards#groups',
            id: 'sidenav-dashboards-groups',
            icon: ApplicationsIcon,
            group: 'Dashboards',
          },
        ],
      },
      {
        path: '/troubleshoot',
        activePaths: ['/investigate', '/agentHealth'],
        icon: troubleshootIcon1,
        text: 'Troubleshoot',
        id: 'troubleshoot-sidenavbutton',
        // Union of the modules its rows declare (events / ai_conversations / kg),
        // same reasoning as Optimize below — so the flyout opens for any grant
        // that entitles something inside it, and each row's own module decides
        // what is actually reachable once it is open.
        modules: ['events', 'ai_conversations', 'kg'],
        subItems: [
          {
            text: 'All Events',
            path: '/troubleshoot#all-events',
            id: 'sidenav-troubleshoot-all-events',
            icon: AllEventsIcon,
            module: 'events',
          },
          // module matches the page's own gate (canAccessInvestigations,
          // troubleshoot/index.jsx) -- without it the flyout showed this
          // enabled for a grants-only user the page still turns away with a
          // permission-denied placeholder.
          {
            text: 'Investigations',
            path: '/troubleshoot#investigations',
            id: 'sidenav-troubleshoot-investigations',
            icon: SearchBlueIcon,
            module: 'ai_conversations',
          },
          {
            text: 'Event Resolutions',
            path: '/troubleshoot#event-resolutions',
            id: 'sidenav-troubleshoot-event-resolutions',
            icon: RecommendationResolutionIcon,
            module: 'events',
          },
          // module matches the page's own gate (canAccessKg, troubleshoot/index.jsx).
          {
            text: 'Knowledge Graph',
            path: '/troubleshoot#kg',
            id: 'sidenav-troubleshoot-kg',
            icon: ServiceMapsIcon,
            module: 'kg',
          },
          {
            text: 'Analytics',
            path: '/troubleshoot#analytics',
            id: 'sidenav-troubleshoot-analytics',
            icon: GroupedEventsIcon,
            module: 'events',
          },
        ],
      },
      {
        path: '/automation',
        icon: WorkflowIconWhite,
        text: 'Automations',
        id: 'auto-pilot-sidenavbutton',
        module: 'workflows',
        subItems: [
          { text: 'Automations', path: '/automation#automations', id: 'sidenav-automation-automations', icon: AutomateBlue, module: 'workflows' },
          { text: 'Executions', path: '/automation#executions', id: 'sidenav-automation-executions', icon: dashboardIcon1, module: 'workflows' },
          {
            text: 'Task Runner',
            path: '/automation#task-runner',
            id: 'sidenav-automation-task-runner',
            icon: PlayCircleIcon,
            disabled: !(isAdmin || hasPermission('workflows', 'Execute') || hasPermission('workflows', 'Write')),
            disabledTooltip: missingPermissionMessage('workflows:Execute'),
          },
        ],
      },
      {
        path: '/optimise',
        icon: WhiteOptimizeIcon,
        text: 'Optimize',
        id: 'optimize-sidenavbutton',
        // The union of the modules its sub-items declare, so the section opens for
        // any grant that entitles something inside it — and the sub-item gates
        // decide what is actually reachable once it is open.
        modules: ['spend', 'recommendations', 'autooptimize'],
        subItems: optimizeSections,
      },
      // Tenant-level, not per-account: the gateway usage actions admit every tenant role
      // (tenant_usage included) and scope rows to the caller, so no account check.
      ...(isUiFeatureEnabled('llmGateway')
        ? [
            {
              path: '/ai-gateway',
              icon: WhiteGatewayIcon,
              text: 'AI Gateway',
              id: 'ai-gateway-sidenavbutton',
              subItems: aiGatewaySections,
            },
          ]
        : []),
      {
        path: '/kubernetes',
        activePaths: ['/cloud-account', '/vm'],
        icon: KubernetesClusterIcon,
        text: 'Infra',
        id: 'infra-sidenavbutton',
        subItems: [
          { text: 'K8s', path: '/kubernetes', id: 'sidenav-infra-k8s', module: 'k8s', icon: KubernetesClusterIcon },
          { text: 'Cloud', path: '/cloud-account', id: 'sidenav-infra-cloud', module: 'cloud', icon: CloudAccountIcon },
          // Self-hosted VM fleets (cloud_provider = SelfHosted / account_type = vm).
          // Gated on the `cloud` module: everything the page reads lives in
          // cloud_accounts / cloud_resourses / vm_package, all cloud-module tables.
          { text: 'VM', path: '/vm', id: 'sidenav-infra-vm', module: 'cloud', icon: VmIcon },
        ],
      },
      {
        path: '/tickets',
        icon: ticketsIcon1,
        text: 'Tickets',
        id: 'tickets-sidenavbutton',
        module: 'tickets',
        subItems: [
          { text: 'All Tickets', path: '/tickets#tickets', id: 'sidenav-tickets-all', icon: TicketBlueIcon, module: 'tickets' },
          { text: 'Assigned to me', path: '/tickets#assigned-me', id: 'sidenav-tickets-assigned-me', icon: UserIconOutline, module: 'tickets' },
        ],
      },
    ];
    // Users, Groups, Ownership, Roles and Audit Log all live under this one
    // Access & Users tab as sub-tabs (#access-users, #access-users/groups,
    // #access-users/ownership, #access-users/roles, #access-users/audit-log)
    // — this flyout carries only top-level tabs (see "Keeping Global Search
    // in sync" in app/CLAUDE.md), so they get one row, not five.
    const adminSubItems = [
      {
        text: 'Access & Users',
        path: '/user-management#access-users',
        id: 'sidenav-admin-access-users',
        modules: ['users', 'usergroups', 'ownership', 'audits'],
        icon: User1,
      },
      {
        text: 'Integrations',
        path: '/user-management#integrations',
        id: 'sidenav-admin-integrations',
        module: 'integrations',
        icon: IntegrationsIcon,
      },
      {
        text: 'Notification Rules',
        path: '/user-management#notification-rules',
        id: 'sidenav-admin-notifications',
        module: 'notifications',
        icon: NotificationIcon1,
      },
      // Agents, Tools & MCP, Functions, Providers, Gateway, Egress Filter,
      // Budgets & Limits, Memory Policy and RCA Format all live under this
      // one AI & Tools tab as sub-tabs (docs/ia-consolidation-plan.md, PR 3)
      // — same "one row, not nine" rule as Access & Users above.
      {
        text: 'AI & Tools',
        path: '/user-management#ai-tools',
        id: 'sidenav-admin-ai-tools',
        modules: AI_TOOLS_MODULES,
        icon: AgentIcon,
      },
      {
        text: 'Tenant Settings',
        path: '/user-management#tenant-settings',
        id: 'sidenav-admin-tenant-settings',
        module: 'tenants',
        icon: SettingsIcon,
      },
      // Admin sections registered by extensions (Billing) rather than
      // hardcoded above. Read from the SAME registry the /user-management
      // page builds its tabs from, so the flyout cannot drift from the tab
      // list for anything that's still top-level. Roles is excluded — it
      // merges into Access & Users as a sub-tab (see filterOptions in
      // user-management/index.jsx), same reason Ownership isn't listed here
      // either.
      //
      // No `module` is set on purpose: these self-gate via their own
      // shouldShow(session) and are HIDDEN when it fails, whereas the base
      // sections above always exist and render disabled-with-a-tooltip.
      ...userManagementFilters(session)
        .filter((f) => f.fragment !== 'roles')
        .map((f) => ({
          text: f.name,
          path: `/user-management#${f.fragment}`,
          id: `sidenav-admin-${f.fragment}`,
          icon: f.icon,
        })),
    ];
    // Always rendered (no hasAdminSurfaceAccess() gate) — the page itself
    // 403s a user without access; this used to hide the whole tab instead,
    // e.g. for a custom-role holder with only a per-integration grant.
    items.push({
      path: '/user-management',
      activePaths: ['/accounts'],
      icon: AdminIcon,
      text: 'Admin',
      id: 'admin-sidenav',
      subItems: [
        {
          text: 'Overview',
          path: '/user-management#overview',
          id: 'sidenav-admin-overview',
          icon: SummaryIconBlue,
          // The admin landing dashboard — first here and first in the page's
          // tab strip, so it is the default at /user-management. Gated on
          // every module below it (any one unlocks it, matching
          // hasAdminSurfaceAccess()'s own "any admin module" check), rather
          // than its own: nothing here is exclusively Overview's to read.
          modules: [...new Set(adminSubItems.flatMap((sub) => sub.modules ?? (sub.module ? [sub.module] : [])))],
        },
        ...adminSubItems,
      ],
    });
    for (const section of extraSections) {
      const at = items.findIndex((item) => item.id === section.before);
      items.splice(at === -1 ? items.length : at, 0, section);
    }
    if (!isGrantsOnlyUser(selectedCluster?.value)) return items;
    // An entry is reachable when the user holds :Read on ANY of the modules behind
    // it. Almost every entry has exactly one (`module`); a section whose sub-items
    // read different modules declares them all (`modules`). Gating it on one alone
    // greys the parent out for a holder of another — and a disabled parent gets
    // pointerEvents:'none', so its flyout never opens and a granted sub-item stays
    // unreachable even though the sub-item itself is enabled. The tooltip names
    // every module in the union — naming only the first (e.g. "spend:Read" on an
    // entry any of spend/recommendations/autooptimize would unlock) wrongly
    // implies that one specific grant is required.
    const tooltipForModules = (modules) =>
      modules.length > 1
        ? `You need one of these permissions: ${modules.map((m) => `"${m}:Read"`).join(', ')}. Ask an admin to grant it.`
        : missingPermissionMessage(`${modules[0]}:Read`);
    const gate = (entry) => {
      const modules = entry.modules ?? (entry.module ? [entry.module] : []);
      // A type-level or entry-level integrations.<type> grant (no bare
      // integrations:Read) still unlocks the Integrations entry — same
      // reasoning as hasAnyIntegrationGrant's other callers (account-form.jsx,
      // user-management/index.jsx), and without it this gate greys out
      // Integrations for exactly the per-integration grants #43707 added.
      if (
        modules.length === 0 ||
        modules.some(
          (m) =>
            hasPermission(m, 'Read') ||
            hasGrantOnAccount(m, 'Read', selectedCluster?.value) ||
            (m === 'integrations' && hasAnyIntegrationGrant(session?.permissions))
        )
      ) {
        return entry;
      }
      return { ...entry, disabled: true, disabledTooltip: tooltipForModules(modules) };
    };
    return items.map((item) => {
      const subItems = item.subItems?.map(gate);
      const gated = gate({ ...item, ...(subItems ? { subItems } : {}) });
      if (gated.disabled || !subItems?.length || subItems.some((sub) => !sub.disabled)) {
        return gated;
      }
      // Every sub-item is disabled (and the parent itself has no `module`, e.g.
      // Infra) -- name every distinct module across them (k8s:Read + cloud:Read),
      // not just the first sub-item's, which would wrongly suggest only that one
      // grant unlocks the section.
      const allModules = [...new Set(item.subItems.flatMap((sub) => sub.modules ?? (sub.module ? [sub.module] : [])))];
      return { ...gated, disabled: true, disabledTooltip: tooltipForModules(allModules) };
    });
  }, [selectedCluster?.value, session, llmAnalyserEnabled, assistantName, nubiIconRailUrl, extraSections]);

  // Route/Page Type Detection
  const pageFlags = useMemo(
    () => ({
      isAskNudgebee: router.pathname === '/ask-nudgebee',
      isAskNudgebeeV2: router.pathname === '/ask-nudgebee-v2',
      isInvestigate: router.pathname?.includes('/investigate') || router.pathname?.includes('/investigate2'),
      isWorkflow: router.pathname?.startsWith('/automation/'),
      isOptimize: router.pathname?.includes('/optimise'),
      isTroubleshoot: router.pathname?.includes('/troubleshoot'),
      isHome: router.pathname === '/home',
      isAgentic: router.pathname?.startsWith('/agentic'),
    }),
    [router.pathname]
  );

  const isPlainLayout = pageFlags.isWorkflow;
  const isPaddedLayout = !(pageFlags.isAskNudgebee || pageFlags.isInvestigate || pageFlags.isAskNudgebeeV2);

  // Note: This one is still calculated on render as it's used for the top logo link
  // If you want to optimize this too, you'd need to make the logo a Button with onClick handler similar to above
  // The logo goes to the default landing page, Nubi — the same place `/` sends a fresh sign-in.
  const homeUrl = useMemo(() => getDynamicPath('/ask-nudgebee', router), [router]);

  // Handlers
  const handleSwitchAccountClose = () => {
    setOpenSwitchAccount(false);
    setSwitchAccountRecommendedTenant(undefined);
  };

  const openFlyout = (item, anchorEl) => {
    clearTimeout(flyoutCloseTimer.current);
    setFlyout(item.subItems?.length ? { item, anchorEl } : null);
  };

  const scheduleFlyoutClose = () => {
    clearTimeout(flyoutCloseTimer.current);
    flyoutCloseTimer.current = setTimeout(() => setFlyout(null), FLYOUT_CLOSE_DELAY_MS);
  };

  const cancelFlyoutClose = () => clearTimeout(flyoutCloseTimer.current);

  const handleFlyoutNavigate = (targetPath) => {
    setFlyout(null);
    navigateTo(router, targetPath);
  };

  const openUserMenu = (e) => {
    clearTimeout(userMenuCloseTimer.current);
    setAnchorElUser(e.currentTarget);
  };

  const scheduleUserMenuClose = () => {
    clearTimeout(userMenuCloseTimer.current);
    userMenuCloseTimer.current = setTimeout(() => setAnchorElUser(null), FLYOUT_CLOSE_DELAY_MS);
  };

  const cancelUserMenuClose = () => clearTimeout(userMenuCloseTimer.current);

  const handleSubMenuClick = (subMenu) => {
    setAnchorElUser(null);
    switch (subMenu) {
      case 'Logout':
        logout('/');
        break;
      case 'Switch Tenant':
        setOpenSwitchAccount(true);
        break;
      case 'API Tokens':
        setOpenApiTokens(true);
        break;
    }
  };

  const getMenuItem = createGetMenuItem({
    setAnchorElUser,
    setOpenSwitchAccount,
    setOpenApiTokens,
    handleSubMenuClick,
  });

  return (
    <>
      {isPlainLayout ? (
        <>
          <Head>
            {!brandingLoading && favicon && <link rel='icon' href={favicon} />}
            {
              /* Gated like the favicon and the logo above. Ungated, this painted
                DEFAULT_TITLE ("Nudgebee") for the frames before the branding
                config resolved, so a partner deployment visibly flashed the
                Nudgebee name in the browser tab on every page load. No title
                until it resolves is the intended trade — the tab shows the URL
                for an instant instead of the wrong brand. */
              !brandingLoading && <title>{baseTitle}</title>
            }
          </Head>
          {/* Mounted here too so the AccountGuard "Switch Tenant" CTA works
              on plain-layout pages (e.g. the workflow builder). */}
          <LayoutHeaderActionSlot
            open={openSwitchAccount}
            title={'Switch Tenant'}
            onClose={handleSwitchAccountClose}
            recommendedTenantName={switchAccountRecommendedTenant}
          />
          {children}
        </>
      ) : (
        <>
          <Head>
            {!brandingLoading && favicon && <link rel='icon' href={favicon} />}
            {/* Gated for the same reason as the plain-layout branch above. */ !brandingLoading && <title>{baseTitle}</title>}
          </Head>
          {/* Rendered outside <Head> — next/head only walks immediate children
              for tag extraction, so a slot returning a wrapper Component (vs.
              inline JSX) drops the tags. next/script with the default
              afterInteractive strategy injects itself regardless of position. */}
          {renderSlot('LayoutHeadExtras')}

          <ApiTokens open={openApiTokens} title={'API Tokens'} onClose={() => setOpenApiTokens(false)} />
          <LayoutHeaderActionSlot
            open={openSwitchAccount}
            title={'Switch Tenant'}
            onClose={handleSwitchAccountClose}
            recommendedTenantName={switchAccountRecommendedTenant}
          />

          <Box sx={{ display: 'flex', alignItems: 'stretch', justifyContent: 'center' }}>
            {!isRenderedInIframe() && !pageFlags.isWorkflow && (
              <Box sx={{ width: COLLAPSED_WIDTH, ...styles.sideDrawer }}>
                <Box className='inner-side-drawer'>
                  <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', marginTop: 'var(--ds-space-3)' }}>
                    {/* eslint-disable-next-line @next/next/no-img-element */}
                    {/* oxlint-disable nextjs/no-img-element -- dynamic branding URL; next/image requires static domain allowlist */}
                    {!brandingLoading &&
                      logoSrc &&
                      (() => {
                        const logo = (
                          <img
                            src={logoSrc}
                            alt={baseTitle}
                            aria-label={baseTitle}
                            width={50}
                            height={40}
                            style={{ maxWidth: ds.space.mul(0, 25), maxHeight: ds.space.mul(1, 10), objectFit: 'contain' }}
                          />
                        );
                        // While gated, the logo is a mark, not a link. It sat outside the
                        // locked wrapper below, so clicking it started a navigation the
                        // route guard then reversed — a visible flash, and the one place
                        // "nothing is clickable" visibly wasn't true.
                        //
                        // Dropped rather than dimmed: the rail is greyed because those are
                        // destinations you cannot reach yet, but a faded brand mark just
                        // reads as a broken page.
                        return railLocked ? (
                          logo
                        ) : (
                          <Link href={homeUrl} passHref>
                            {logo}
                          </Link>
                        );
                      })()}
                    {/* oxlint-enable nextjs/no-img-element */}
                  </Box>
                  <Box sx={styles.separator} />

                  {menuItems.map((item, idx) => (
                    <React.Fragment key={item.id || `${item.text}-${idx}`}>
                      {/* A separator's own sx (styles.subSeparator/styles.separator) draws a
                          `display: 'list-item'` rule with a fixed, left-aligned width — it needs
                          to stay a direct child of .inner-side-drawer to render at that position.
                          Wrapping the whole .map() output (separators included) in the dimming
                          Box below used to push every separator to the left edge instead. */}
                      {['troubleshoot-sidenavbutton', 'infra-sidenavbutton', 'tickets-sidenavbutton'].includes(item.id) && (
                        <Box sx={styles.subSeparator} />
                      )}
                      <Box sx={railLocked ? { pointerEvents: 'none', opacity: 0.35, filter: 'grayscale(1)' } : undefined}>
                        <SideDrawerButton
                          item={item}
                          isFlyoutOpen={!!flyout && flyout.item.id === item.id}
                          onHoverOpen={railLocked ? undefined : openFlyout}
                          onHoverClose={railLocked ? undefined : scheduleFlyoutClose}
                        />
                      </Box>
                    </React.Fragment>
                  ))}

                  <SubNavFlyout
                    item={flyout?.item}
                    anchorEl={flyout?.anchorEl}
                    onMouseEnter={cancelFlyoutClose}
                    onMouseLeave={scheduleFlyoutClose}
                    onNavigate={handleFlyoutNavigate}
                  />

                  {/* Auto-launches the first-login sidebar walkthrough once; renders nothing. */}
                  {/* Both tours point at rail items — pointless while the rail is
                      `pointer-events: none` at 35% opacity, and worse than pointless if a
                      tour library still manages to focus/scroll to a target a user cannot
                      click. Held until the rail is live.

                      `pathname !== SETUP_ROUTE` too, not just `!navLocked` — the same gap
                      PendingAgentInstallBanner below is guarded against: SetupCenter's own
                      account-create callback can flip navLocked false while the user is
                      still on /setup mid-wizard (see that banner's comment for the exact
                      mechanism). Without the route check, the welcome card can pop up over
                      the Setup Center's own "waiting for agent" panel — and since
                      PREFERENCE_APP_TOUR_SEEN latches the instant the user clicks "Let's go"
                      (FirstLoginTour.jsx), clicking through there burns the one-shot flag
                      before the user ever reaches a finished dashboard. */}
                  {!navLocked && router.pathname !== SETUP_ROUTE && <FirstLoginTour />}

                  {/* Offers a section's guided tour on first visit (Troubleshoot); renders nothing. */}
                  {!navLocked && router.pathname !== SETUP_ROUTE && <SectionFirstVisitTour />}

                  <Box sx={styles.userMenuContainer}>
                    {/* b-Cortex/AI & Tools opens a modal, not a navigation, so the
                        route guard's redirect never catches a click here while
                        gated — it needs its own lock, same treatment as the rail
                        above. The account menu below stays reachable on purpose:
                        signing out must work regardless of gate state. */}
                    <Box sx={{ mb: 'var(--ds-space-3)', ...(railLocked ? { pointerEvents: 'none', opacity: 0.35, filter: 'grayscale(1)' } : {}) }}>
                      <NubiBrainNav surface='dark' />
                    </Box>
                    <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
                      <IconButton
                        id='account-setting'
                        onMouseEnter={openUserMenu}
                        onMouseLeave={scheduleUserMenuClose}
                        onClick={openUserMenu}
                        size='small'
                      >
                        <Box>
                          <SafeIcon alt='Settings Icon' src={ProfileOutlineIcon} width={16} height={16} />
                        </Box>
                      </IconButton>

                      {getUserSession()?.tenant?.name && (
                        <Tooltip title={getUserSession()?.tenant?.name} placement='right'>
                          <Typography
                            data-testid='sidebar-tenant-name'
                            sx={{
                              fontSize: 'var(--ds-text-caption)',
                              fontWeight: 'var(--ds-font-weight-semibold)',
                              color: ds.background[100],
                              maxWidth: ds.space.mul(1, 12),
                              textAlign: 'center',
                              mb: 'var(--ds-space-1)',
                            }}
                          >
                            {getUserSession()?.tenant?.name}
                          </Typography>
                        </Tooltip>
                      )}
                      <Menu
                        id='menu-appbar'
                        sx={{ pointerEvents: 'none' }}
                        anchorEl={anchorElUser}
                        anchorOrigin={{ vertical: 'top', horizontal: 'right' }}
                        keepMounted
                        transformOrigin={{ vertical: 'top', horizontal: 'left' }}
                        open={Boolean(anchorElUser)}
                        onClose={() => setAnchorElUser(null)}
                        autoFocus={false}
                        disableAutoFocus
                        disableEnforceFocus
                        disableRestoreFocus
                        slotProps={{
                          paper: {
                            onMouseEnter: cancelUserMenuClose,
                            onMouseLeave: scheduleUserMenuClose,
                            sx: {
                              pointerEvents: 'auto',
                              minWidth: 360,
                              maxWidth: 360,
                              maxHeight: 'none',
                              outline: 'none',
                              border: 'none',
                              borderRadius: 'var(--ds-overlay-radius)',
                              boxShadow: 'var(--ds-overlay-shadow)',
                              backgroundColor: 'var(--ds-overlay-bg)',
                            },
                          },
                        }}
                        MenuListProps={{ sx: { outline: 'none', py: 'var(--ds-overlay-padding-y)' } }}
                      >
                        {avatarSubMenu.map((setting) => getMenuItem(setting))}
                      </Menu>
                    </Box>
                  </Box>
                </Box>
              </Box>
            )}

            <Box sx={{ display: 'flex', flexDirection: 'column', width: '100%' }}>
              {/* Nubi's page has its own title bar and account picker in the composer.
                  Setup has none: all its bar ever held there was the Help menu,
                  whose only entry, Documentation, sits on the Setup card. */}
              {!isRenderedInIframe() && !pageFlags.isWorkflow && !pageFlags.isAskNudgebee && router.pathname !== SETUP_ROUTE && (
                <ErrorBoundary resetKey={router.pathname}>
                  <Header1 />
                </ErrorBoundary>
              )}
              <Box
                sx={{
                  // Nubi runs edge to edge beside its sub-nav, with no page gutter.
                  maxWidth: pageFlags.isAskNudgebee ? 'none' : `calc(100vw - ${COLLAPSED_WIDTH}px - ${ds.space.mul(0, 45)})`,
                  width: pageFlags.isAskNudgebee ? '100%' : `calc(100vw - ${COLLAPSED_WIDTH}px - ${ds.space.mul(0, 42)})`,
                  minWidth: 0,
                  px: pageFlags.isAskNudgebee || pageFlags.isAskNudgebeeV2 ? 0 : ds.space.mul(1, 10),
                  backgroundColor:
                    pageFlags.isOptimize || pageFlags.isTroubleshoot || pageFlags.isAgentic
                      ? ds.background[100]
                      : pageFlags.isAskNudgebee
                      ? ds.background[100]
                      : ds.background[300],
                  ...styles.body,
                  position: 'relative',
                  paddingBottom: isPaddedLayout ? ds.space[3] : 0,
                }}
              >
                <Container maxWidth={false} sx={{ maxWidth: ds.space.mul(0, 900) }} style={{ paddingInline: 0 }}>
                  {gateLoading && router.pathname !== SETUP_ROUTE ? (
                    <Loader />
                  ) : (
                    <Box
                      sx={navLocked && router.pathname !== SETUP_ROUTE ? { pointerEvents: 'none', opacity: 0.35, filter: 'grayscale(1)' } : undefined}
                    >
                      {/* Reminder for a Kubernetes account whose install command was never
                          run. Lives here, not on one page: the add-cluster modal is reachable
                          from the header everywhere, so the reminder has to follow the user.

                          Suppressed on /setup specifically — not on `navLocked`, which is not
                          the same condition. The K8s wizard's own account-create callback
                          (`refreshReadiness` in SetupCenter) re-reads the gate the instant step
                          1 submits, so `navLocked` flips false while the user is still on
                          /setup watching step 2 (the install command, waiting for the agent).
                          Gating on navLocked would let this banner render at exactly that
                          moment, stacked on the card's own "waiting for agent" state for the
                          same account. The route is the one thing that stays true for as long
                          as the duplicate would.

                          A page with a tab strip claims it and renders it below the tabs.

                          Also off on Nubi's page: its header and composer are fixed-position
                          and would sit over a banner stacked above the chat. */}
                      {bannerClaims === 0 && router.pathname !== SETUP_ROUTE && !pageFlags.isAskNudgebee && (
                        <ErrorBoundary resetKey={router.asPath}>
                          <PendingAgentInstallBanner />
                        </ErrorBoundary>
                      )}
                      <PendingAgentInstallBannerHostContext.Provider value={bannerHost}>
                        <ErrorBoundary resetKey={router.asPath}>{children}</ErrorBoundary>
                      </PendingAgentInstallBannerHostContext.Provider>
                    </Box>
                  )}
                </Container>
              </Box>
            </Box>
          </Box>
          {!isRenderedInIframe() && renderSlot('LayoutFloatingOverlay')}
        </>
      )}
    </>
  );
};

export default withAuth(PageLayout);

// Styles
const styles = {
  sideDrawer: {
    zIndex: 100,
    backgroundColor: 'var(--ds-sidebar-bg, var(--ds-brand-600))',
    minHeight: '100vh',
    transition: 'all ease 0.2s',
    boxShadow: 'none',
    display: 'flex',
    justifyContent: 'start',
    alignItems: 'center',
    flexDirection: 'column',
    p: 0,
    pt: 0,
    position: 'sticky',
    top: 0,
    '& .inner-side-drawer': {
      position: 'sticky',
      display: 'flex',
      flexDirection: 'column',
      justifyContent: 'center',
      alignItems: 'center',
      gap: 'var(--ds-space-0)',
      overflow: 'hidden',
      top: 0,
      height: '100vh',
    },
    '& button': {
      py: 'var(--ds-space-4)',
      width: ds.space.mul(1, 19),
      height: ds.space.mul(1, 15),
      display: 'flex',
      justifyContent: 'center',
      textAlign: 'left',
      borderRadius: 0,
      transition: 'background-color 0.2s ease',
      '@media (max-width:1535px)': {
        py: 'var(--ds-space-2)',
        height: ds.space.mul(1, 13),
      },
      '&:hover': {
        backgroundColor: NAV_ITEM_HOVER_BG,
      },
    },
  },
  flyoutPaper: {
    pointerEvents: 'auto',
    minWidth: ds.space.mul(0, 110),
    backgroundColor: SIDEBAR_FLYOUT_BG,
    backgroundImage: 'none',
    color: ds.background[100],
    borderRadius: '0 var(--ds-overlay-radius) var(--ds-overlay-radius) 0',
    border: 'none',
    boxShadow: 'none',
    overflow: 'hidden',
    padding: `var(--ds-space-2) 0`,
    animation: 'sidenavFlyoutEnter var(--ds-overlay-enter-duration) var(--ds-overlay-enter-easing)',
    '@keyframes sidenavFlyoutEnter': {
      '0%': { opacity: 0, transform: `translateX(${ds.space.mul(0, -4)})` },
      '100%': { opacity: 1, transform: 'translateX(0)' },
    },
  },
  flyoutItem: {
    fontSize: 'var(--ds-text-body)',
    color: SIDEBAR_FLYOUT_TEXT,
    minHeight: 'unset',
    borderRadius: 'var(--ds-radius-md)',
    display: 'flex',
    alignItems: 'center',
    gap: 'var(--ds-space-3)',
    mx: 'var(--ds-space-2)',
    padding: 'var(--ds-space-2) var(--ds-space-4) var(--ds-space-2) var(--ds-space-3)',
    transition: `background-color ${ds.motion.micro} ${ds.motion.ease}, color ${ds.motion.micro} ${ds.motion.ease}, border-left-color ${ds.motion.micro} ${ds.motion.ease}`,
    '&:hover': { backgroundColor: FLYOUT_ITEM_HOVER_BG, color: ds.background[100], '& .flyout-item-icon': { opacity: 1 } },
    '&.Mui-selected': {
      backgroundColor: NAV_ITEM_HIGHLIGHT_BG,
      // blue-400 over blue-500 — the deeper blue muddies against the dark panel.
      borderLeftColor: ds.blue[400],
      color: ds.background[100],
      fontWeight: 'var(--ds-font-weight-semibold)',
      '& .flyout-item-icon': { opacity: 1 },
      '&:hover': { backgroundColor: FLYOUT_ITEM_HOVER_BG },
    },
  },
  flyoutItemCount: {
    ml: 'auto',
  },
  flyoutItemIcon: {
    display: 'inline-flex',
    alignItems: 'center',
    justifyContent: 'center',
    flexShrink: 0,
    width: `${FLYOUT_ICON_PX}px`,
    height: `${FLYOUT_ICON_PX}px`,
    opacity: 0.72,
    transition: `opacity ${ds.motion.micro} ${ds.motion.ease}`,
    '& img, & svg': { filter: 'brightness(0) invert(1)' },
  },
  // Same type treatment as the ds menus' section header (OverlaySection), dimmed
  // for the dark panel, and inset to line up with the row icons below it.
  flyoutGroupLabel: {
    mx: ds.space[2],
    padding: `${ds.space[2]} ${ds.space[3]} ${ds.space[1]}`,
    fontSize: ds.text.caption,
    fontWeight: ds.weight.semibold,
    color: FLYOUT_GROUP_TEXT,
    textTransform: 'uppercase',
    letterSpacing: '0.02em',
  },
  flyoutDivider: { mx: ds.space[4], my: ds.space[2] },
  body: {
    transition: 'ease 0.2s',
    flexGrow: 1,
    display: 'flex',
    alignItems: 'center',
    flexDirection: 'column',
  },
  railButton: {
    width: `${COLLAPSED_WIDTH}px`,
    minWidth: 0,
    borderRadius: 0,
    px: 0,
    '&:hover': { backgroundColor: NAV_ITEM_HOVER_BG },
  },
  railButtonFlyoutOpen: {
    backgroundColor: NAV_ITEM_HOVER_BG,
  },
  activeButton: {
    background: NAV_ITEM_HIGHLIGHT_BG,
  },
  activeIndicator: {
    width: ds.space[1],
    height: '100%',
    position: 'absolute',
    left: 0,
    background: ds.accent,
  },
  iconContainer: {
    display: 'flex',
    flexDirection: 'column',
    alignItems: 'center',
    gap: 0,
  },
  iconWrapper: {
    width: ds.space.mul(0, 10),
    height: ds.space.mul(0, 10),
    display: 'flex',
    alignItems: 'center',
    justifyContent: 'center',
    position: 'relative',
    '@media (max-width:1535px)': {
      width: ds.space.mul(0, 9),
      height: ds.space.mul(0, 9),
    },
  },
  iconLabel: {
    paddingTop: 'var(--ds-space-3)',
    paddingBottom: 'var(--ds-space-1)',
    lineHeight: ds.space[1],
    textTransform: 'capitalize',
    fontFamily: 'Roboto',
    fontWeight: 'var(--ds-font-weight-regular)',
    fontSize: '10px',
    color: ds.background[100],
    '@media (max-width:1535px)': {
      fontSize: '10px',
    },
  },
  separator: {
    width: ds.space.mul(0, 23),
    marginY: ds.space[1],
    height: '0.5px',
    background: ds.background[100],
    display: 'list-item',
    '::marker': { content: '""' },
  },
  subSeparator: {
    width: ds.space.mul(0, 23),
    marginY: ds.space[1],
    height: '0.25px',
    opacity: '50%',
    background: ds.gray[400],
    display: 'list-item',
    '::marker': { content: '""' },
  },
  userMenuContainer: {
    marginTop: 'auto',
    paddingBottom: 'var(--ds-space-2)',
    '& button': {
      height: ds.space.mul(1, 5),
      py: 'var(--ds-space-4)',
    },
  },
};
