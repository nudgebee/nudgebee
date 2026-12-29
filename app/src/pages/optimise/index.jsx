import { useState, useEffect, useMemo, useRef } from 'react';
import dynamic from 'next/dynamic';
import AnchorComponent from '@components/common/navigation/AnchorComponent';
import PermissionDeniedContent from '@components/common/navigation/PermissionDeniedContent';
import ErrorBoundary from '@shared/ErrorBoundary';
import SummaryView from '@components/optimise-new/summary/SummaryView';
import { useRouter } from 'next/router';
import {
  OptimizeSummaryIcon,
  DollarIcon,
  RecommendationResolutionIcon,
  SecuritytoolsBlue,
  ToolIconBlue,
  LLMConsumptionIcon,
  AutomateBlue,
  BetaIcon,
  BillingIcon,
} from '@assets';
import {
  canOnAccount,
  canReadSpend,
  hasFeatureAccess,
  hasGrantOnAccount,
  hasPermission,
  hasReadAccess,
  isGrantsOnlyUser,
  missingPermissionMessage,
  withAuth,
} from '@lib/auth';
import { useData } from '@context/DataContext';
import { useSecurityTabCounts } from '@hooks/useSecurityTabCounts';
import { DropdownMenu as DsDropdownMenu } from '@ui/DropdownMenu';
import { Button as DsButton } from '@ui/Button';
import KeyboardArrowDownIcon from '@mui/icons-material/KeyboardArrowDown';
import SafeIcon from '@shared/icons/SafeIcon';
import { ds } from '@utils/colors';

// Only one tab is visible at a time; lazy-load the rest to cut initial JS.
const OptimizeNewPage = dynamic(() => import('@components/optimise-new/OptimizeNewPage'), { ssr: false });
const SpendView = dynamic(() => import('@components/optimise-new/spend/SpendView'), { ssr: false });
const ResolutionsView = dynamic(() => import('@components/optimise-new/ResolutionsView'), { ssr: false });
const SecurityView = dynamic(() => import('@components/optimise-new/SecurityView'), { ssr: false });
const AutoOptimizeTabs = dynamic(() => import('@components/autopilot/tables/AutoOptimizeTabs'), { ssr: false });
const CostAnalyser = dynamic(() => import('@components/llm/cost-analyser/CostAnalyser'), { ssr: false });

// Filter state OptimizeNewPage syncs to the URL (updateUrl). The Cost and
// Configuration tabs are the same component reading these params at mount, so
// a search applied on one tab would otherwise carry into the other — e.g.
// ?category=Configuration&search=… written by the Configuration tab turns the
// Cost tab into a second Configuration list. Dropped from tab links so every
// tab switch starts from that tab's own defaults.
const TAB_SCOPED_FILTER_PARAMS = ['category', 'search', 'severity', 'account', 'safety', 'rules', 'status', 'savings', 'seen'];

// Fragments renamed in-app but still live in already-sent notifications, the
// FinOps apply CTA and user bookmarks. Rewritten to the current fragment on
// load so those links keep landing on the right tab. Backend producers
// (api-server, llm-server, notifications-server) still emit the old values by
// design — this is the app-side compatibility shim.
const LEGACY_FRAGMENT_ALIASES = { recommendations: 'cost', 'cost-analyser': 'llm-analyser' };

const Optimise = () => {
  const router = useRouter();
  const { selectedCluster } = useData();
  const [activeTab, setActiveTab] = useState(null);
  // 4 is the Security tab. Its sub-tab strip is the only place these counts
  // render, so nothing fetches them until the reader is actually looking at it.
  const securityCounts = useSecurityTabCounts(activeTab === 4);
  const [subTab, setSubTab] = useState(0);
  const [openCreateAutoOptimize, setOpenCreateAutoOptimize] = useState(false);
  const [openCreateAutoOptimizeType, setOpenCreateAutoOptimizeType] = useState(null);
  // Gate the admin-only tab on mount so the first client render matches the
  // server HTML (hasReadAccess reads a client-populated session) — avoids any
  // hydration mismatch; the tab resolves on the next tick.
  const [isMounted, setIsMounted] = useState(false);
  // LLM_ANALYSER is a per-tenant feature flag (not a deployment env var), so it
  // can only be resolved client-side via hasFeatureAccess — same pattern as
  // UPGRADE_PLANNER.
  const [llmAnalyserEnabled, setLlmAnalyserEnabled] = useState(false);
  // Guards the one-shot fragment rewrites below (legacy alias, Summary
  // landing). The hash-resolution effect re-runs whenever filterOptions
  // changes identity (securityCounts, isMounted…), and firing a second
  // router.replace while the first is still in flight makes Next abort it
  // with an uncaught "Cancel rendering route".
  const didAliasFragment = useRef(false);

  useEffect(() => {
    setIsMounted(true);
  }, []);

  useEffect(() => {
    hasFeatureAccess('LLM_ANALYSER')
      .then(setLlmAnalyserEnabled)
      .catch(() => setLlmAnalyserEnabled(false));
  }, []);

  // Show the LLM Analyser to anyone with read access to the account in scope —
  // tenant admins (read/write), account admins, and namespace admins all pass,
  // matching the backend authorization on the `ai_*` cost actions. `isTenantAdmin`
  // was too strict and hid the tab from account admins (#33341). Still gated by
  // the LLM_ANALYSER tenant feature flag.
  // Matches the sidebar's own gate on these rows (optimizeSections,
  // layout/index.jsx): a grants-only user needs Read on at least one of a
  // row's modules; anyone else (built-in role) passes unrestricted. Without
  // this, a tab the sidebar hides could still be reached by typing its URL,
  // since nothing here re-checked the module grant.
  const canAccessModule = (modules) =>
    !isGrantsOnlyUser(selectedCluster?.value) ||
    modules.some((m) => hasPermission(m, 'Read') || hasGrantOnAccount(m, 'Read', selectedCluster?.value));
  // Names every module in a union gate (e.g. Spend's spend/recommendations) --
  // naming only one would wrongly imply that specific grant is required when
  // either one unlocks the tab.
  const moduleTooltip = (modules) =>
    modules.length > 1
      ? `You need one of these permissions: ${modules.map((m) => `"${m}:Read"`).join(', ')}. Ask an admin to grant it.`
      : missingPermissionMessage(`${modules[0]}:Read`);

  const filterOptions = useMemo(
    () =>
      [
        {
          name: 'Spend',
          id: 'spend',
          fragment: 'spend',
          value: 0,
          icon: BillingIcon,
          iconSize: 18,
          betaIcon: true,
          disabled: !canAccessModule(['spend', 'recommendations']),
          disabledTooltip: moduleTooltip(['spend', 'recommendations']),
        },
        {
          name: 'Summary',
          id: 'summary',
          fragment: 'summary',
          value: 1,
          icon: OptimizeSummaryIcon,
          disabled: !canAccessModule(['recommendations']),
          disabledTooltip: missingPermissionMessage('recommendations:Read'),
        },
        // Labelled and keyed "Cost". `id` stays 'recommendations' so the tab
        // anchor (#anchor-tab-recommendations) and its e2e/tour hooks don't
        // move; only the URL fragment changed from 'recommendations' to 'cost'.
        // The old fragment is still written by backend notifications, the FinOps
        // agent prompt and the apply CTA, plus shared/bookmarked links —
        // LEGACY_FRAGMENT_ALIASES rewrites it to 'cost' on load.
        {
          name: 'Cost',
          id: 'recommendations',
          fragment: 'cost',
          value: 2,
          icon: DollarIcon,
          iconSize: 18,
          disabled: !canAccessModule(['recommendations']),
          disabledTooltip: missingPermissionMessage('recommendations:Read'),
        },
        {
          name: 'Configuration',
          id: 'configuration',
          fragment: 'configuration',
          value: 3,
          icon: ToolIconBlue,
          iconSize: 18,
          disabled: !canAccessModule(['recommendations']),
          disabledTooltip: missingPermissionMessage('recommendations:Read'),
        },
        {
          name: 'Security',
          id: 'security',
          fragment: 'security',
          value: 4,
          icon: SecuritytoolsBlue,
          disabled: !canAccessModule(['recommendations']),
          disabledTooltip: missingPermissionMessage('recommendations:Read'),
          // `count` renders as a Chip beside the label (Tabs.jsx). Undefined
          // until the counts resolve, which is what keeps the strip from
          // flashing a row of zeroes on first paint.
          tabOptions: [
            { id: 'image-scan', text: 'Image Scan', value: 0, fragment: 'image-scan', count: securityCounts?.imageScan },
            { id: 'cis-scan', text: 'CIS Scan', value: 1, fragment: 'cis-scan', count: securityCounts?.cisScan },
            {
              id: 'vm-vulnerabilities',
              text: 'VM Vulnerabilities',
              value: 2,
              fragment: 'vm-vulnerabilities',
              count: securityCounts?.vmVulnerabilities,
            },
            { id: 'cloud-posture', text: 'Cloud Posture', value: 3, fragment: 'cloud-posture', count: securityCounts?.cloudPosture },
          ],
        },
        // Resolutions sits after the three finding tabs because it is the record of
        // what was already actioned, not another list to triage.
        {
          name: 'Resolutions',
          id: 'resolutions',
          fragment: 'resolutions',
          value: 5,
          icon: RecommendationResolutionIcon,
          iconSize: 18,
          disabled: !canAccessModule(['recommendations']),
          disabledTooltip: missingPermissionMessage('recommendations:Read'),
        },
        {
          name: 'Auto Optimize',
          id: 'auto-optimize',
          fragment: 'auto-optimize',
          value: 6,
          icon: AutomateBlue,
          disabled: !canAccessModule(['autooptimize']),
          disabledTooltip: missingPermissionMessage('autooptimize:Read'),
          tabOptions: [
            { id: 'Optimizations', text: 'Optimizations', value: 0, fragment: 'optimizations' },
            { id: 'approvals', text: 'Approvals', value: 1, fragment: 'approvals' },
          ],
        },
        // Auto Optimize stays at a fixed index 6 so it sits BEFORE this
        // feature-flagged tab. AnchorComponent renders sub-tabs via
        // filterOptions[activeDropdownTab] (index === value), so a tab with
        // tabOptions (Security and Auto Optimize above) must keep
        // value === array index regardless of the flag.
        isMounted &&
          llmAnalyserEnabled &&
          hasReadAccess(selectedCluster?.value) && {
            name: 'LLM Analyser',
            id: 'llm-analyser',
            // Was 'cost-analyser'; `id` is unchanged. The old fragment is still
            // written by the AI cost Slack digest and is aliased on load.
            fragment: 'llm-analyser',
            value: 7,
            icon: LLMConsumptionIcon,
            iconSize: 18,
          },
      ].filter(Boolean),
    [isMounted, llmAnalyserEnabled, selectedCluster?.value, securityCounts]
  );

  // Spend lands first, but for a user who cannot read spend it would only say
  // so; they land on Summary. The hash moves too, because the tab strip
  // highlights whatever the hash names (or the first tab without one).
  const landOnDefaultTab = () => {
    const summaryTab = filterOptions.find((option) => option.fragment === 'summary');
    if (canReadSpend() || !summaryTab) {
      setActiveTab(0);
      return;
    }
    setActiveTab(summaryTab.value);
    if (!didAliasFragment.current) {
      didAliasFragment.current = true;
      router.replace({ pathname: router.pathname, query: router.query, hash: 'summary' }, undefined, { shallow: true }).catch(() => {});
    }
  };

  useEffect(() => {
    if (!router.isReady) return;
    let hash = router.asPath.split('#')[1];
    // The AI Gateway tab is its own page now. Its old sub-tab ids are still valid
    // there under any section; that page moves the hash to the tab's real one.
    const [gatewayFragment, gatewaySubFragment] = (hash || '').split('/');
    if (gatewayFragment === 'ai-gateway') {
      router.replace(gatewaySubFragment ? `/ai-gateway#monitor/${gatewaySubFragment}` : '/ai-gateway').catch(() => {});
      return;
    }
    // Rewrite a legacy fragment (#recommendations, #cost-analyser) to its
    // current name before anything else reads it, so old notification and
    // bookmark links resolve to the right tab. Keeps ?id= and every other
    // query param; shallow so it doesn't re-run getServerSideProps.
    if (hash && !didAliasFragment.current) {
      const [legacyFragment, legacySubFragment] = hash.split('/');
      const aliasedFragment = LEGACY_FRAGMENT_ALIASES[legacyFragment];
      if (aliasedFragment) {
        didAliasFragment.current = true;
        hash = legacySubFragment ? `${aliasedFragment}/${legacySubFragment}` : aliasedFragment;
        // Fire-and-forget: a fast navigation away rejects this with "Cancel
        // rendering route", which is expected here and not worth surfacing.
        router.replace({ pathname: router.pathname, query: router.query, hash }, undefined, { shallow: true }).catch(() => {});
      }
    }
    // Per-recommendation notification links (?id=) historically targeted #summary,
    // which ignores the id. Route them to the Cost tab, whose detail panel opens
    // the linked recommendation.
    const hasRecDeepLink = typeof router.query.id === 'string' && router.query.id;
    if (hasRecDeepLink && (!hash || hash === 'summary')) {
      const recommendationsTab = filterOptions.find((option) => option.fragment === 'cost');
      if (recommendationsTab) {
        setActiveTab(recommendationsTab.value);
        return;
      }
    }
    if (!hash || !filterOptions.length) {
      landOnDefaultTab();
      return;
    }
    // Configuration used to be a card on the Cost tab, so shared and bookmarked
    // links still carry ?category=Configuration with the Cost fragment (old
    // #recommendations, aliased to #cost above). That tab no longer queries the
    // category, so honouring the hash would land the reader on an empty list;
    // send them to the tab that now owns it.
    const categoryParam = router.query.category;
    const wantsConfiguration = Array.isArray(categoryParam) ? categoryParam.includes('Configuration') : categoryParam === 'Configuration';
    if (hash.split('/')[0] === 'cost' && wantsConfiguration) {
      const configurationTab = filterOptions.find((option) => option.fragment === 'configuration');
      if (configurationTab) {
        // Rewrite the URL rather than only moving activeTab: the tab strip parses
        // the hash itself, so leaving #cost there would render the Configuration
        // list under a highlighted Cost tab. Dropping the now-redundant category
        // param keeps the link shareable.
        const { category: _legacyCategory, ...query } = router.query;
        router.replace({ pathname: router.pathname, query, hash: 'configuration' }, undefined, { shallow: true });
        setActiveTab(configurationTab.value);
        return;
      }
    }
    const [fragment, subFragment] = hash.split('/');
    const filter = filterOptions.find((option) => option.fragment === fragment);
    if (!filter) {
      landOnDefaultTab();
      return;
    }
    setActiveTab(filter.value);
    if (subFragment && filter.tabOptions) {
      const sub = filter.tabOptions.find((tab) => tab.fragment === subFragment);
      if (sub) {
        setSubTab(sub.value);
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [filterOptions, router.query.id, router.isReady]);

  const handleOpenCreateAutoOptimize = (type) => {
    setOpenCreateAutoOptimizeType(type);
    setOpenCreateAutoOptimize(true);
  };

  const handleCloseCreateAutoOptimize = () => {
    setOpenCreateAutoOptimizeType('');
    setOpenCreateAutoOptimize(false);
  };

  const activeOption = filterOptions.find((option) => option.value === activeTab);

  const createAutoOptimizeButton =
    activeTab === 6 && !activeOption?.disabled && canOnAccount('autooptimize', 'Write', selectedCluster?.value) ? (
      <DsDropdownMenu
        align='end'
        disablePortal={false}
        items={[
          {
            id: 'continuous_rightsize',
            label: (
              <span style={{ display: 'flex', alignItems: 'center' }}>
                Continuous Vertical Right Sizing
                <SafeIcon src={BetaIcon} alt='Beta Icon' width={25} height={20} style={{ marginLeft: ds.space[1] }} />
              </span>
            ),
            onSelect: () => handleOpenCreateAutoOptimize('continuous_rightsize'),
          },
          { id: 'horizontal_rightsize', label: 'Horizontal Right Sizing', onSelect: () => handleOpenCreateAutoOptimize('horizontal_rightsize') },
          { id: 'vertical_rightsize', label: 'Scheduled Vertical Right Sizing', onSelect: () => handleOpenCreateAutoOptimize('vertical_rightsize') },
          { id: 'pvc_rightsize', label: 'PVC Right Sizing', onSelect: () => handleOpenCreateAutoOptimize('pvc_rightsize') },
        ]}
        trigger={
          <DsButton id='create-auto-optimize' tone='primary' size='md' composition='text+icon' icon={<KeyboardArrowDownIcon fontSize='small' />}>
            Create Auto Optimize
          </DsButton>
        }
      />
    ) : null;

  return (
    <>
      <AnchorComponent
        manageRoute={true}
        disableHoverSubmenu
        filterOptions={filterOptions}
        tabScopedQueryParams={TAB_SCOPED_FILTER_PARAMS}
        onChangeFilter={(val, subVal) => {
          setActiveTab(val);
          setSubTab(subVal || 0);
        }}
        buttonComponent={createAutoOptimizeButton}
      />
      {activeTab !== null && (
        <ErrorBoundary key={activeTab}>
          {activeOption?.disabled && <PermissionDeniedContent message={activeOption.disabledTooltip} />}
          {activeTab === 0 && !activeOption?.disabled && <SpendView />}
          {activeTab === 1 && !activeOption?.disabled && <SummaryView />}
          {activeTab === 2 && !activeOption?.disabled && <OptimizeNewPage />}
          {activeTab === 3 && !activeOption?.disabled && <OptimizeNewPage lockedCategory='Configuration' />}
          {activeTab === 4 && !activeOption?.disabled && <SecurityView subTab={subTab} />}
          {activeTab === 5 && !activeOption?.disabled && <ResolutionsView />}
          {activeTab === 6 && !activeOption?.disabled && (
            <AutoOptimizeTabs
              subTab={subTab}
              openCreateAutoOptimize={openCreateAutoOptimize}
              openCreateAutoOptimizeType={openCreateAutoOptimizeType}
              handleOpenCreateAutoOptimize={handleOpenCreateAutoOptimize}
              handleCloseCreateAutoOptimize={handleCloseCreateAutoOptimize}
            />
          )}
          {activeTab === 7 && <CostAnalyser />}
        </ErrorBoundary>
      )}
    </>
  );
};

export default withAuth(Optimise);
