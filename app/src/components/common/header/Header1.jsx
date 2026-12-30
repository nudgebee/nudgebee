import { useState, useEffect, useRef, useMemo, useCallback } from 'react';
import dynamic from 'next/dynamic';
import { headerMenuExtras, navSections } from '@lib/authHooks';
import Box from '@mui/material/Box';
import { Typography } from '@mui/material';
import DOMPurify from 'dompurify';
import { ds } from 'src/utils/colors';
import { Button as DsButton } from '@ui/Button';
import Chip from '@ui/Chip';
import DsTooltip from '@ui/Tooltip';
import { Divider as DsDivider } from '@ui/Divider';
import { Banner } from '@ui/Banner';
import AdminIconBlue from '@assets/header/AdminIconBlue.icon.svg';
import AutopilotIconBlue from '@assets/header/AutopilotIconBlue.icon.svg';
import ClusterIconBlue from '@assets/header/ClusterIconBlue.icon.svg';
import AgentIconBlue from '@assets/header/agent_icon_blue.icon.svg';
import HomeIconBlue from '@assets/header/HomeIconBlue.icon.svg';
import OptimiseIconBlue from '@assets/header/OptimiseIconBlue.icon.svg';
import GatewayIconBlue from '@assets/header/GatewayIconBlue.icon.svg';
import TicketIconBlue from '@assets/header/TicketIconBlue.icon.svg';
import TroubleshootIconBlue from '@assets/header/TroubleshootIconBlue.icon.svg';
import HelpOutlineDarkIcon from '@assets/new/help-circle-dark.svg';
import NotificationOutlineIconDark from '@assets/new/bell-icon-dark.svg';
import DocumentationIcon from '@assets/header/Documentation.svg';
import newAwsLogo from '@assets/logo/aws_logo.png';
import GroupingIcon from '@assets/header/group-icon.svg';
import ApplicationGroupingIcon from '@assets/kubernetes/app-nodes-icons/ApplicationsIconBlue.icon.svg';
import VmServerIcon from '@assets/new/vm-server.svg';
import DashboardIconBlue from '@assets/home/Dashboard_Gauge_Icon.svg';
import OuK8sIcon from '@assets/ou-management/kubernetes_icon.icon.svg';
import JiraIcon from '@assets/jira_icon.icon.svg';
import GithubIcon from '@assets/github-icon.icon.svg';
import SlackIcon from '@assets/slack_icon.icon.svg';
import MsTeamsIcon from '@assets/ou-management/ms_teams.icon.svg';
import GChatIcon from '@assets/gchat-icon.icon.svg';
import ServiceNowIcon from '@assets/auto-pilot/service-now.svg';
import ExternalLinkIcon from '@assets/external-link-icon.svg';
import PodsIcon from '@assets/home/new/pods_icon.icon.svg';
import azureAuth from '@assets/authentication/azure.svg';
import googleAuth from '@assets/authentication/google.svg';
import WorkflowIconBlue from '@assets/workflow/workflow-icon-blue.icon.svg';

import SafeIcon from '@shared/icons/SafeIcon';
import { useRouter } from 'next/router';
import { useSetupGate } from '@context/SetupGateContext';
import { useData } from '@context/DataContext';
import { hasWriteAccess } from '@lib/auth';
import apiKubernetes from '@api1/kubernetes';
import apiUser from '@api1/user';
import ClusterDropdown from '@shared/navigation/ClusterDropDown';
import GlobalPageSearch from '@shared/navigation/GlobalPageSearch';
import { useSession } from 'next-auth/react';
import { DropdownMenu } from '@ui/DropdownMenu';
import GuidesMenu from '@components/onboarding/GuidesMenu';
import KeyboardArrowDownIcon from '@mui/icons-material/KeyboardArrowDown';
// All four modals are click-gated inside the "Connect Account" dropdown, which
// is only exposed on admin pages. But this Header is rendered by the global
// PageLayout on every authenticated route, so importing the modals statically
// pulled their full transitive tree (form libs, MUI, api1 modules) into the
// shared layout chunk on every page — including /home, where none of it is
// used. next/dynamic + the mount latches below keep that code out of the
// initial bundle and fetch it on first open instead.
const K8sAccountModal = dynamic(() => import('@components/integrations/modal/K8sAccountModal'), { ssr: false });
const JiraAccountModal = dynamic(() => import('@components/integrations/modal/JiraAccountModal'), { ssr: false });
const GithubAccountModal = dynamic(() => import('@components/integrations/modal/GithubAccountModal'), { ssr: false });
const ServiceNowAccountModal = dynamic(() => import('@components/integrations/modal/ServiceNowAccountModal'), { ssr: false });
import { Select } from '@ui/Select';
import apiAppGrouping from '@api1/application-groupings';
import BackButton from '@components/common/buttons/BackButton';
import Link from 'next/link';
import apiAccount from '@api1/account';
import { useTenantBranding } from '@hooks/useTenantBranding';
import { docsUrl } from '@lib/externalUrls';
import CampaignOutlinedIcon from '@mui/icons-material/CampaignOutlined';
import CustomDrawer from '@shared/CustomDrawer';
import ProductUpdatesDrawerContent from '@shared/widgets/ProductUpdatesDrawerContent';
import { useProductUpdates } from '@hooks/useProductUpdates';

const AGENT_UPGRADE_DOCS_URL = docsUrl('/docs/installation/agent/installation/upgrade/');

// Top-of-page banners are full-width bars, not cards: square, bottom border only,
// content centred on the bar's midline. Banner has no prop for this, so the frame
// overrides its root through the class it accepts (the descendant selector
// out-ranks Banner's own single-class rule).
const GLOBAL_BANNER_FRAME_SX = {
  '& .global-banner': { borderRadius: 0, borderWidth: '0 0 1px 0', alignItems: 'center' },
  '& a': { color: ds.blue[600], textDecoration: 'underline', '&:hover': { textDecoration: 'none' } },
};

/**
 * Banner for the top of the page. Unlike Banner's stacked `title`, the title is a
 * lead-in on the same line as the message. `html` is the message as a (sanitised)
 * HTML string, for callers whose copy carries a link.
 */
const GlobalBanner = ({ title, html, testId, ...bannerProps }) => (
  <Box data-testid={testId} sx={GLOBAL_BANNER_FRAME_SX}>
    <Banner
      {...bannerProps}
      className='global-banner'
      message={
        <>
          {title && (
            <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mr: ds.space[2] }}>
              {title}
            </Box>
          )}
          <span dangerouslySetInnerHTML={{ __html: DOMPurify.sanitize(html, { ADD_ATTR: ['target', 'rel'] }) }} />
        </>
      }
    />
  </Box>
);

// The bar's message is an HTML string (it carries a link); a menu item takes its text.
const htmlToText = (html) => new DOMParser().parseFromString(html, 'text/html').body.textContent || '';

const Header1 = ({ showBorder = false }) => {
  const { data } = useSession({ required: true });
  const router = useRouter();
  const { locked: setupLocked } = useSetupGate();
  const { assistantName, baseTitle, nubiIconUrl } = useTenantBranding();
  const { selectedCluster, allCluster } = useData();
  const selectedClusterRef = useRef(selectedCluster);
  // The header is sticky at the top of the scroll, so anything else that wants to stick
  // has to start below it -- and its height is not a constant (the search row reflows,
  // and a tenant's branding can change the logo's size). Publish the measured height as
  // --app-header-height for those callers; they fall back to 0px, which only means they
  // stick flush with the top instead of under the header.
  const stickyHeaderRef = useRef(null);
  useEffect(() => {
    const el = stickyHeaderRef.current;
    if (!el || typeof ResizeObserver === 'undefined') {
      return undefined;
    }
    const publish = () => document.documentElement.style.setProperty('--app-header-height', `${Math.round(el.offsetHeight)}px`);
    publish();
    const observer = new ResizeObserver(publish);
    observer.observe(el);
    return () => {
      observer.disconnect();
      document.documentElement.style.removeProperty('--app-header-height');
    };
  }, []);
  selectedClusterRef.current = selectedCluster;
  const isAlertOpen = useRef(false);

  const productUpdates = useProductUpdates();
  const { markAllSeen: markProductUpdatesSeen } = productUpdates;
  const [updatesDrawerOpen, setUpdatesDrawerOpen] = useState(false);
  const [updatesSeenSnapshot, setUpdatesSeenSnapshot] = useState(null);
  const openProductUpdates = () => {
    // Snapshot the pre-open high-water-mark so the drawer can still flag "New"
    // items on the entries the user is about to view. Advancing the mark is
    // handled by the effect below, not here — see its comment for why.
    setUpdatesSeenSnapshot(productUpdates.lastSeenAt);
    setUpdatesDrawerOpen(true);
  };

  // Advance the "last seen" high-water-mark whenever the drawer is open.
  // Calling markAllSeen inside the click handler is racy: the badge renders
  // before the initial fetch resolves (unreadCount computes optimistically
  // against a null high-water-mark), so a quick click lands while `updates`
  // is still empty and markAllSeen no-ops on its own guard. Running it from
  // an effect keyed on `markProductUpdatesSeen`'s identity — which changes
  // when `newestPublishedAt` becomes non-null — retries the write once data
  // has loaded, so the badge persists as cleared across reloads.
  useEffect(() => {
    if (updatesDrawerOpen) {
      markProductUpdatesSeen();
    }
  }, [updatesDrawerOpen, markProductUpdatesSeen]);

  const [anchorActiveTab, setAnchorActiveTab] = useState('');
  const [snackbarOpen, setSnackbarOpen] = useState(false);
  const [snackbarTitle, setSnackbarTitle] = useState('');
  const [snackbarMsg, setSnackbarMsg] = useState('');
  // A disconnected agent makes the whole page stale, so its banner is rendered
  // critical (red) and non-dismissible. The version-update banner stays warning.
  const [snackbarCritical, setSnackbarCritical] = useState(false);
  const [showReloadNotification, setShowReloadNotification] = useState(false);
  const [reloadMsg, setReloadMsg] = useState('');
  const [showK8sAccountModal, setShowK8sAccountModal] = useState(false);
  const [guidesOpen, setGuidesOpen] = useState(false);
  const [showJiraAccountModal, setShowJiraAccountModal] = useState(false);
  const [showGitHubAccountModal, setShowGitHubAccountModal] = useState(false);
  const [showServiceNowAccountModal, setShowServiceNowAccountModal] = useState(false);
  // Mount latches for the dynamically-imported modals above. A dynamic modal
  // only fetches its chunk once it is actually rendered, so we latch on first
  // open (chunk fetches then), then stay mounted so the `openModal` prop keeps
  // driving the show/hide transition as before.
  const [k8sModalMounted, setK8sModalMounted] = useState(false);
  const [jiraModalMounted, setJiraModalMounted] = useState(false);
  const [githubModalMounted, setGithubModalMounted] = useState(false);
  const [serviceNowModalMounted, setServiceNowModalMounted] = useState(false);
  const handleOpenK8sModal = useCallback(() => {
    setK8sModalMounted(true);
    setShowK8sAccountModal(true);
  }, []);
  const handleOpenJiraModal = useCallback(() => {
    setJiraModalMounted(true);
    setShowJiraAccountModal(true);
  }, []);
  const handleOpenGithubModal = useCallback(() => {
    setGithubModalMounted(true);
    setShowGitHubAccountModal(true);
  }, []);
  const handleOpenServiceNowModal = useCallback(() => {
    setServiceNowModalMounted(true);
    setShowServiceNowAccountModal(true);
  }, []);
  const [activeGroup, setActiveGroup] = useState({ label: ' ', value: ' ' });
  const [allAppGroupNames, setAllAppGroupNames] = useState([{}]);
  const [groupId, setGroupId] = useState(router.query.groupId ?? '');
  const [loading, setLoading] = useState(false);
  const [slackAccountsCount, setSlackAccountsCount] = useState(0);
  const [gChatAccountsCount, setGChatAccountsCount] = useState(0);

  const isGroupingRoute = useMemo(() => {
    return router.pathname.includes('grouping');
  }, [router.pathname]);

  useEffect(() => {
    let cancelled = false;
    const fetchIntegrationCounts = async () => {
      try {
        const [slackRes, gChatRes] = await Promise.all([apiAccount.getMessagingPlatform('slack'), apiAccount.getMessagingPlatform('google_chat')]);
        if (cancelled) {
          return;
        }
        setSlackAccountsCount(slackRes?.data?.length || 0);
        const configuredGChatCount = gChatRes?.data?.filter((item) => item?.channels).length || 0;
        setGChatAccountsCount(configuredGChatCount);
      } catch (error) {
        if (cancelled) {
          return;
        }
        console.error('Failed to fetch Slack/GChat integration counts:', error);
        setSlackAccountsCount(0);
        setGChatAccountsCount(0);
      }
    };

    if (anchorActiveTab.connectAccountButton && hasWriteAccess()) {
      fetchIntegrationCounts();
    }
    return () => {
      cancelled = true;
    };
  }, [anchorActiveTab]);

  useEffect(() => {
    if (isGroupingRoute) {
      setLoading(true);
      apiAppGrouping
        .listAllApplicationGroupNames()
        .then((res) => {
          const allNames =
            res?.map((item) => ({
              label: item.name,
              value: item.id,
              id: item.id,
            })) || [];
          setAllAppGroupNames(allNames);
        })
        .finally(() => {
          setLoading(false);
        });
    }
  }, [isGroupingRoute, groupId]);

  useEffect(() => {
    if (groupId && allAppGroupNames.length) {
      const group = allAppGroupNames.find((item) => item.id == groupId);
      if (group) {
        setActiveGroup(group);
      }
    }
  }, [allAppGroupNames]);

  useEffect(() => {
    if (router.query.groupId != groupId) {
      setGroupId(router.query.groupId);
    }
  }, [router.query]);

  const handleChangeGroup = (groupValue) => {
    router.push(groupValue ? `/grouping?groupId=${groupValue}` : '/grouping');
  };

  // Help-menu items for the DS DropdownMenu. Computed inline (NOT memoised) so
  // late-loading EE bundles whose `registerHeaderMenuExtra(...)` side-effect
  // runs AFTER Header1's first render are still picked up on the next
  // re-render. The `close` callback is a no-op — DropdownMenu auto-closes on
  // item select; extras may invoke it before deferred side-effects anyway.
  const buildHelpMenuItems = () => {
    const close = () => {};
    const items = [
      ...(setupLocked
        ? []
        : [
            {
              label: 'Browse guides',
              icon: <SafeIcon src={HelpOutlineDarkIcon} alt='Guides' />,
              onSelect: () => setGuidesOpen(true),
            },
          ]),
      {
        label: 'Documentation',
        icon: <SafeIcon src={DocumentationIcon} alt='Documentation' />,
        onSelect: () => window.open(docsUrl('/docs/features/'), '_blank', 'noopener'),
      },
    ];
    headerMenuExtras().forEach(({ id, getItem }) => {
      if (setupLocked && id === 'chatwoot-trigger') return;
      const item = getItem?.(data, close);
      if (item) items.push({ ...item, id });
    });
    return items;
  };

  const headerItems = useMemo(() => {
    const baseOptions = [
      {
        name: 'Home',
        route: '/home',
        icon: HomeIconBlue,
        showActiveCluster: true,
        clusterDetailButton: true,
      },
      {
        // The fleet-wide overview across every provider's accounts. /kubernetes
        // is intentionally absent here — it is a pure redirector (spinner only),
        // so giving it a header entry would flash "Account Overview" for a beat
        // before it resolves to the cluster detail page's own title.
        name: 'Account Overview',
        route: '/overview',
        icon: ClusterIconBlue,
        showActiveCluster: false,
        connectClusterButton: true,
      },
      {
        name: 'Cluster Details',
        route: '/kubernetes/details/',
        icon: ClusterIconBlue,
        showActiveCluster: true,
      },
      {
        name: 'Agent Details',
        route: '/agentHealth',
        icon: AgentIconBlue,
        showActiveCluster: true,
        showBackButton: true,
      },
      {
        name: 'Accounts',
        route: '/accounts/account-form',
        icon: AdminIconBlue,
        showActiveCluster: false,
        showBackButton: true,
      },
      {
        name: 'Troubleshoot',
        route: '/troubleshoot',
        icon: TroubleshootIconBlue,
        showActiveCluster: false,
        clusterDetailButton: false,
      },
      {
        name: 'Troubleshoot',
        route: '/investigate',
        icon: TroubleshootIconBlue,
        showActiveCluster: true,
        disableDropdown: true,
        connectAccountButton: false,
        showBackButton: true,
      },
      {
        name: 'Optimize',
        route: '/optimise',
        icon: OptimiseIconBlue,
        showActiveCluster: false,
        clusterDetailButton: false,
      },
      {
        name: 'Optimize',
        route: '/optimise-old',
        icon: OptimiseIconBlue,
        showActiveCluster: false,
        clusterDetailButton: false,
      },
      {
        // Tenant-level: usage is scoped to the caller, not to an account, so no
        // account dropdown (same as Optimize, which this page used to be a tab of).
        name: 'AI Gateway',
        route: '/ai-gateway',
        icon: GatewayIconBlue,
        showActiveCluster: false,
        clusterDetailButton: false,
      },
      {
        name: 'Automation',
        route: '/automation',
        icon: WorkflowIconBlue,
        // Tenant-level like Troubleshoot / Optimize above: the listing carries
        // its own multi-select Account filter, so the global cluster dropdown
        // would be a second, conflicting account control.
        clusterDetailButton: false,
        showActiveCluster: false,
      },
      {
        name: 'Auto Pilot',
        route: '/auto-pilot/task/[TaskDetails]',
        icon: AutopilotIconBlue,
        clusterDetailButton: false,
        showActiveCluster: false,
        showBackButton: true,
      },
      {
        name: 'Auto Pilot',
        route: '/auto-pilot/auto-playbook/task/[ExecutionDetails]',
        icon: AutopilotIconBlue,
        clusterDetailButton: false,
        showActiveCluster: false,
      },
      {
        name: 'Tickets',
        route: '/tickets',
        icon: TicketIconBlue,
        showActiveCluster: false,
        connectAccountButton: false,
      },
      {
        name: 'Admin',
        route: '/user-management',
        icon: AdminIconBlue,
        showActiveCluster: false,
        connectAccountButton: true,
      },
      {
        name: 'Accounts',
        route: '/user-management#integrations',
        icon: ClusterIconBlue,
        showActiveCluster: false,
        connectAccountButton: true,
      },
      {
        name: 'Agent Health',
        route: '/agentHealth',
        showActiveCluster: true,
      },
      {
        name: 'Monitoring',
        route: '/monitoring',
      },
      {
        name: 'Investigation',
        route: '/investigate',
        icon: TroubleshootIconBlue,
        showActiveCluster: true,
        disableDropdown: true,
        connectAccountButton: false,
        showBackButton: true,
      },
      {
        name: 'Account Detail',
        route: '/cloud-account',
        icon:
          selectedCluster?.cloud_provider == 'Azure'
            ? azureAuth
            : selectedCluster?.cloud_provider == 'AWS'
            ? newAwsLogo
            : selectedCluster?.cloud_provider == 'GCP'
            ? googleAuth
            : '',
        showActiveCluster: true,
        connectAccountButton: false,
      },
      {
        name: 'Virtual Machines',
        route: '/vm',
        icon: VmServerIcon,
        // Same shape as Cloud/K8s details: the page is scoped to one account and
        // the global dropdown is how you switch it. handleDropdownChange sends a
        // SelfHosted pick here and a cloud/K8s pick back to its own page.
        showActiveCluster: true,
        connectAccountButton: false,
      },
      {
        name: 'Application Group',
        route: '/grouping',
        icon: GroupingIcon,
        connectAccountButton: false,
        showGroupingDropdown: true,
        showBackButton: true,
      },
      {
        name: 'Dashboards',
        route: '/dashboards',
        icon: DashboardIconBlue,
        showActiveCluster: false,
        connectAccountButton: false,
      },
      {
        name: (
          <>
            {assistantName}, <span style={{ color: ds.gray[500], fontWeight: 'var(--ds-font-weight-regular)' }}>your AI assistant.</span>
          </>
        ),
        route: '/ask-nudgebee',
        icon: nubiIconUrl,
        connectAccountButton: false,
        showGroupingDropdown: false,
        showActiveCluster: true,
      },
      {
        name: (
          <>
            {assistantName}, <span style={{ color: ds.gray[500], fontWeight: 'var(--ds-font-weight-regular)' }}>your AI assistant.</span>
          </>
        ),
        route: '/ask-nudgebee-v2',
        icon: nubiIconUrl,
        connectAccountButton: false,
        showGroupingDropdown: false,
        showActiveCluster: true,
      },
      {
        name: 'Pod Details',
        route: '/kubernetes/podDetails/[PodDetails]',
        icon: PodsIcon,
        showBackButton: true,
      },
      {
        name: 'User Feedbacks',
        route: '/internal/user-feedback',
        showActiveCluster: true,
      },
      {
        name: 'Automation Builder',
        route: '/automation',
        icon: WorkflowIconBlue,
        showActiveCluster: true,
        connectClusterButton: false,
        showBackButton: true,
      },
      {
        name: 'Optimize',
        route: '/agentic/optimize',
        icon: OptimiseIconBlue,
        showActiveCluster: false,
      },
    ];
    // Routes of sections an extension registers (registerNavSection) carry their own title.
    for (const section of navSections()) {
      for (const h of section.headers ?? []) {
        baseOptions.push({
          name: h.name,
          route: h.route,
          icon: h.icon,
          showActiveCluster: false,
          clusterDetailButton: false,
          showBackButton: !!h.showBackButton,
        });
      }
    }
    return baseOptions;
  }, [selectedCluster]);

  // Fold any legacy per-cluster K8s-agent banner keys into the consolidated
  // user-preferences object once per mount.
  useEffect(() => {
    apiUser.migrateLegacyK8sAgentSnackbarPrefs();
  }, []);

  useEffect(() => {
    setSnackbarOpen(false);
    setSnackbarTitle('');
    setSnackbarMsg('');
    setSnackbarCritical(false);

    if (!selectedCluster || Object.keys(selectedCluster).length === 0 || selectedCluster.cloud_provider !== 'K8s') {
      return;
    }

    // A disconnected agent means every value on the page is stale. Surface it up front
    // as a critical, non-dismissible banner — always shown, never gated by the
    // per-cluster dismiss flag (that only silences the informational version banner).
    if (selectedCluster?.agent?.status === 'NOT_CONNECTED') {
      setSnackbarCritical(true);
      setSnackbarOpen(true);
      setSnackbarTitle('Agent disconnected');
      setSnackbarMsg('The data shown may be stale — do not rely on it until the agent reconnects.');
      return;
    }

    if (apiUser.isK8sAgentSnackbarDismissed(selectedCluster.value)) {
      return;
    }

    apiKubernetes.getLatestVersions().then((res) => {
      // Use ref to read the latest selectedCluster, not the stale closure value
      const cluster = selectedClusterRef.current;
      if (!cluster || cluster.cloud_provider !== 'K8s') return;
      // A late response must not repaint over the critical disconnected banner (or a
      // dismissed one): if the cluster went disconnected/dismissed while this call was
      // in flight, bail rather than overwrite the message under a stale snackbarCritical.
      if (cluster?.agent?.status === 'NOT_CONNECTED' || apiUser.isK8sAgentSnackbarDismissed(cluster.value)) return;

      if (res.data?.nudgebee_list_versions && res.data?.nudgebee_list_versions?.agent_version_latest != cluster.agent?.version) {
        let snackMessage = '';
        let disconnectedService = [];
        setSnackbarOpen(true);
        setSnackbarTitle('Agent update available');
        snackMessage = `<span>Version ${res.data?.nudgebee_list_versions?.agent_version_latest} of the ${baseTitle} agent is available. Follow <a href="${AGENT_UPGRADE_DOCS_URL}" target="_blank" rel="noopener noreferrer">the upgrade guide</a> to update.</span>`;
        if (cluster.agent?.connection_status) {
          const connectionStatus = cluster.agent?.connection_status;
          if (!connectionStatus.relayConnection) {
            disconnectedService.push('Relay');
          }
          if (!connectionStatus.prometheusConnection) {
            disconnectedService.push('Prometheus');
          }
          if (!connectionStatus.alertManagerConnection) {
            disconnectedService.push('Alert Manager');
          }
        }
        if (disconnectedService && disconnectedService.length > 0) {
          snackMessage = snackMessage + ` The ${disconnectedService.join(', ')} services are disconnected.`;
        }
        setSnackbarMsg(snackMessage);
      }
    });
  }, [selectedCluster]);

  useEffect(() => {
    const matchedTab = headerItems.find((item) => {
      if (router.pathname === item.route && item.name !== 'Cluster Details') {
        return true;
      }
      return !!(
        (item.name === 'Cluster Details' && item.route === router.asPath.slice(0, 20)) ||
        (item.name === 'Account Detail' && item.route === router.asPath.slice(0, 14))
      );
    });
    if (matchedTab) {
      const isDashboardGroups = router.pathname === '/dashboards' && router.asPath.includes('#groups');
      setAnchorActiveTab({
        name: isDashboardGroups ? 'Application Group' : matchedTab.name,
        icon: isDashboardGroups ? ApplicationGroupingIcon : matchedTab.icon,
        showActiveCluster: matchedTab.showActiveCluster,
        disableDropdown: matchedTab.disableDropdown ?? false,
        connectClusterButton: matchedTab.connectClusterButton,
        connectAccountButton: matchedTab.connectAccountButton,
        showGroupingDropdown: matchedTab.showGroupingDropdown,
        clusterDetailButton: matchedTab.clusterDetailButton,
        showBackButton: matchedTab.showBackButton ?? false,
      });
    } else {
      setAnchorActiveTab({ name: '', icon: '' });
    }
    if (['/tickets', '/user-management', '/kubernetes'].some((path) => router.pathname.startsWith(path))) {
      setSnackbarOpen(false);
    }
  }, [router.pathname, router.asPath, headerItems]);

  // Capture the version this tab booted with — once, when the session first
  // resolves (data is null while useSession is loading). We deliberately never
  // overwrite it during the tab's life: a stale long-lived tab must keep
  // remembering its original version so the deploy nudge below can fire. A full
  // page reload remounts this component and re-captures the now-current version,
  // which clears the nudge.
  //
  // sessionStorage (not localStorage) so the booted version is scoped to THIS
  // tab. With shared localStorage, a second tab booting on the new version would
  // clobber an older tab's stored version, and the older tab would then read the
  // new value, match, and silently skip its deploy nudge.
  const bootVersionCaptured = useRef(false);
  useEffect(() => {
    if (data?.appVersion && !bootVersionCaptured.current) {
      bootVersionCaptured.current = true;
      sessionStorage.setItem('appVersion', data.appVersion);
      setShowReloadNotification(false);
    }
  }, [data?.appVersion]);

  // Nudge to refresh when the server starts serving a newer version than the one
  // this tab booted with (detected when the session refetches a new appVersion).
  // Requiring a present bootedVersion avoids false positives on first load /
  // cleared storage and on local dev where NEXT_PUBLIC_APP_VERSION is unset
  // (data.appVersion falsy). Keying on the version (not tab changes) makes the
  // nudge proactive and lets a manual dismiss stick.
  useEffect(() => {
    const bootedVersion = sessionStorage.getItem('appVersion');
    if (data?.appVersion && bootedVersion && data.appVersion !== bootedVersion) {
      setShowReloadNotification(true);
      setReloadMsg('Please consider refreshing the page to get the latest changes.');
    } else {
      setShowReloadNotification(false);
      setReloadMsg('');
    }
  }, [data?.appVersion]);

  const handleDropdownChange = (e) => {
    const currentRouter = router;
    // Extract the hash (e.g., "auto-runbooks")
    const fragment = currentRouter?.asPath?.split('#')?.[1] || '';
    const hashString = fragment ? `#${fragment}` : '';

    // 0. Handle switching TO / AWAY FROM a self-hosted VM fleet.
    //
    // Kept ahead of the cloud/K8s branches because it is the only case keyed on
    // the *provider* rather than the page: /vm is a single tenant-level route
    // (no per-account path segment), so picking a self-hosted account from any
    // account-scoped page lands there, and picking anything else while on /vm
    // has to leave. Falling through to the branches below would push a
    // SelfHosted id at /cloud-account/details/, which has no provider to render.
    //
    // Home is the exception: it renders a VM fleet's overview itself, so the
    // pick stays there like any other account's does.
    if (e.cloud_provider === 'SelfHosted' && currentRouter.pathname !== '/home') {
      updateClusterState(e);
      // Preserve the tab when already on /vm; enter on Summary otherwise.
      currentRouter.push(`/vm?accountId=${e.value}${currentRouter.pathname === '/vm' ? hashString || '#summary' : '#summary'}`);
      return;
    }
    if (currentRouter.pathname === '/vm') {
      updateClusterState(e);
      currentRouter.push(e.cloud_provider === 'K8s' ? `/kubernetes/details/${e.value}#summary` : `/cloud-account/details/${e.value}#summary`);
      return;
    }

    // 1. Handle switching TO Kubernetes FROM Cloud Account
    if (currentRouter.pathname.indexOf('/cloud-account/details/') > -1 && e.cloud_provider == 'K8s') {
      updateClusterState(e);
      currentRouter.push(`/kubernetes/details/${e.value}`);
      return;
    }

    // 2. Handle switching TO Cloud Account FROM Kubernetes
    else if (
      e.value &&
      currentRouter.pathname.indexOf('/kubernetes/details/') > -1 &&
      ['AWS', 'Azure', 'GCP', 'CloudFoundry'].includes(e.cloud_provider)
    ) {
      updateClusterState(e);
      currentRouter.push(`/cloud-account/details/${e.value}`);
      return;
    }

    // 3. Handle same-view switching (staying on details page)
    const accountId = currentRouter?.query?.accountId || currentRouter.query?.KubernetesDetails || currentRouter.query?.CloudAccountDetails || '';

    if (accountId && accountId != e.value) {
      if (
        ['AWS', 'Azure', 'GCP', 'CloudFoundry'].includes(e.cloud_provider) &&
        !['Home', 'Auto Pilot', 'Agent Details'].includes(anchorActiveTab.name)
      ) {
        // Cloud accounts usually default to tab=0 (Summary)
        currentRouter.push(`/cloud-account/details/${e.value}#summary`);
      } else if (e.cloud_provider == 'K8s' && !['Home', 'Auto Pilot', 'Agent Details'].includes(anchorActiveTab.name)) {
        // Kubernetes preserves the specific view via hash
        currentRouter.push(`/kubernetes/details/${e.value}${hashString}`);
      }
    }

    updateClusterState(e);
  };

  // Helper to reduce repetitive state updates
  const updateClusterState = (_e) => {
    setSnackbarOpen(false);
    setSnackbarTitle('');
    setSnackbarMsg('');
    setSnackbarCritical(false);
  };

  const handleCloseSnackbar = () => {
    setSnackbarOpen(false);
    apiUser.setK8sAgentSnackbarDismissed(selectedCluster?.value, true);
  };

  // The alert page is opened during an incident, so a notice that says nothing about the alert
  // is listed behind the bell there instead of sitting above it. The agent-disconnected banner
  // is not one of them: it says the evidence on the page may be stale.
  const onAlertPage = router.pathname === '/investigate';
  const quietNotices = onAlertPage
    ? [
        snackbarOpen &&
          !snackbarCritical && {
            label: snackbarTitle,
            description: htmlToText(snackbarMsg),
            onSelect: () => window.open(AGENT_UPGRADE_DOCS_URL, '_blank', 'noopener,noreferrer'),
          },
        showReloadNotification && {
          label: 'New version deployed',
          description: reloadMsg,
          onSelect: () => window.location.reload(),
        },
      ].filter(Boolean)
    : [];

  const handleClusterData = (clusterOption) => {
    if (clusterOption.length == 0 && !isAlertOpen.current) {
      isAlertOpen.current = true;
      alert('Currently No kubernetes cluster is configured, Please add a kubernetes cluster');
      router.push('/accounts/account-form?cloudProvider=K8S');
    }
  };

  return (
    <>
      {k8sModalMounted && <K8sAccountModal openModal={showK8sAccountModal} handleClose={() => setShowK8sAccountModal(false)} />}
      {jiraModalMounted && <JiraAccountModal openModal={showJiraAccountModal} handleClose={() => setShowJiraAccountModal(false)} />}
      {githubModalMounted && <GithubAccountModal openModal={showGitHubAccountModal} handleClose={() => setShowGitHubAccountModal(false)} />}
      {serviceNowModalMounted && (
        <ServiceNowAccountModal openModal={showServiceNowAccountModal} handleClose={() => setShowServiceNowAccountModal(false)} />
      )}
      {snackbarOpen && (snackbarCritical || !onAlertPage) && (
        <GlobalBanner
          tone={snackbarCritical ? 'critical' : 'warning'}
          dismissible={!snackbarCritical}
          onDismiss={handleCloseSnackbar}
          title={snackbarTitle}
          html={snackbarMsg}
        />
      )}
      {showReloadNotification && !onAlertPage && (
        <GlobalBanner tone='warning' dismissible onDismiss={() => setShowReloadNotification(false)} title='New version deployed' html={reloadMsg} />
      )}

      <Box
        id='app-sticky-header'
        ref={stickyHeaderRef}
        sx={{
          zIndex: 20,
          boxShadow: `0px ${ds.space[0]} ${ds.space[5]} ${ds.space[0]} ${ds.gray.alpha[100]}`,
          width: '100%',
          position: 'sticky',
          top: '0px',
        }}
      >
        <Box
          sx={{
            width: '100%',
            background: ds.background[100],
            borderBottom: `2px solid ${ds.headerDivider}`,
          }}
        >
          <Box
            sx={{
              display: 'grid',
              // Content-based outer columns (heading / right-side actions) so a short
              // heading or a light actions column doesn't waste a fixed share of the
              // header, with the search column absorbing whatever space is left over
              // (and centering its own content within that flexible track — see its
              // own justifyContent below). Trade-off vs. the earlier fixed 20/40/40
              // split: the search column's width now varies with how busy the other
              // two columns are on a given page, instead of staying constant everywhere.
              gridTemplateColumns: 'auto 1fr auto',
              alignItems: 'center',
              background: ds.background[100],
              height: ds.space.mul(0, 28),
              px: ds.space[6],
              gap: ds.space[3],
            }}
          >
            <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-start', gap: ds.space[2] }}>
              {anchorActiveTab.showBackButton && <BackButton />}
              <Box sx={{ display: 'flex', alignItems: 'center' }}>
                {anchorActiveTab.icon && (
                  <Box sx={{ mx: ds.space[2], display: 'flex', alignItems: 'center' }}>
                    <SafeIcon src={anchorActiveTab.icon} width={26} height={26} alt={anchorActiveTab.name} />
                  </Box>
                )}
                <Typography
                  sx={{ fontFamily: ds.font.display, fontSize: 'var(--ds-text-heading)', fontWeight: ds.weight.semibold, color: ds.gray[700] }}
                >
                  {anchorActiveTab.name}
                </Typography>
              </Box>
            </Box>
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], justifyContent: 'center', flex: 1 }}>
              {/* Global search is the only control in this header that navigates,
                  and unlike everything around it, it is not behind an
                  `anchorActiveTab` flag — so on `/setup`, where that never
                  resolves, it renders while the rest of the bar goes quiet.
                  Every result it offers is a route the gate bounces straight
                  back, so it promises a journey it cannot deliver.

                  Hidden, not disabled: a greyed search box invites a click and
                  explains nothing. Product Updates and Notifications hide the
                  same way below — a fresh, locked tenant has no updates or
                  notifications of its own yet, so both read as clutter on
                  this page. Help stays, since it opens docs rather than
                  anything scoped to the tenant. */}
              {!setupLocked && <GlobalPageSearch hasClusterDropdown={anchorActiveTab.showActiveCluster} />}
            </Box>
            <Box display={'flex'} alignItems={'center'} justifyContent={'flex-end'} gap={ds.space[3]}>
              <Box sx={{ display: 'flex', flexDirection: 'row', alignItems: 'center', gap: ds.space[2] }}>
                {anchorActiveTab.connectClusterButton && hasWriteAccess() && allCluster?.some((c) => c.cloud_provider?.toUpperCase() === 'K8S') && (
                  <DsButton
                    onClick={() => {
                      router.push(`/accounts/account-form?cloudProvider=K8S`);
                    }}
                    size='md'
                    tone='primary'
                  >
                    Connect cluster
                  </DsButton>
                )}
                {anchorActiveTab.connectAccountButton && hasWriteAccess() && (
                  <DropdownMenu
                    align='end'
                    trigger={
                      <DsButton tone='secondary' size='md' icon={<KeyboardArrowDownIcon />} iconPlacement='end'>
                        Connect Account
                      </DsButton>
                    }
                    items={[
                      {
                        label: 'Kubernetes',
                        icon: <OuK8sIcon width={18} height={18} />,
                        onSelect: handleOpenK8sModal,
                      },
                      {
                        label: 'Jira',
                        icon: <JiraIcon width={18} height={18} />,
                        onSelect: handleOpenJiraModal,
                      },
                      {
                        label: 'Github',
                        icon: <GithubIcon width={18} height={18} />,
                        onSelect: handleOpenGithubModal,
                      },
                      {
                        label: 'ServiceNow',
                        icon: <SafeIcon src={ServiceNowIcon} alt='servicenow' width={18} height={18} />,
                        onSelect: handleOpenServiceNowModal,
                      },
                      {
                        label: 'Slack',
                        icon: <SlackIcon width={18} height={18} />,
                        // Match old ButtonMenu semantics: already-configured integrations
                        // are disabled to communicate "can't add another".
                        disabled: slackAccountsCount > 0,
                        onSelect: () => window.open('/api/integrations/slack/install', '_blank'),
                      },
                      {
                        label: 'Teams',
                        icon: <MsTeamsIcon width={18} height={18} />,
                        onSelect: () => router.push('/accounts/account-form?cloudProvider=msteams'),
                      },
                      {
                        label: 'Google Chat',
                        icon: <GChatIcon width={18} height={18} />,
                        disabled: gChatAccountsCount > 0,
                        onSelect: () => router.push('/accounts/account-form?cloudProvider=google_chat'),
                      },
                    ]}
                  />
                )}
                {anchorActiveTab.showActiveCluster && (
                  <Box
                    id='global-cluster-filter'
                    sx={{
                      // Height aligned with ds/Button size='md' (32px) so the cluster
                      // picker sits flush next to the "detail view" button. Border,
                      // radius, hover, and focus halo borrowed from ds/Select trigger.
                      display: 'flex',
                      alignItems: 'center',
                      position: 'relative',
                      height: ds.space.mul(0, 16),
                      backgroundColor: ds.background[100],
                      border: `1px solid ${ds.gray[300]}`,
                      borderRadius: ds.radius.md,
                      transition: 'border-color 120ms ease, box-shadow 120ms ease, background-color 120ms ease',
                      '&:hover': {
                        borderColor: ds.gray[400],
                        backgroundColor: ds.background[200],
                      },
                      '&:focus-within': {
                        borderColor: ds.blue[500],
                        boxShadow: `0 0 0 3px ${ds.blue[100]}`,
                      },
                      // Force the inner MUI Autocomplete (CustomDropdown.jsx hardcodes
                      // minHeight: '36px' on the Autocomplete root + MUI defaults push
                      // the OutlinedInput to ~40px) to fit the 32px shell. Needs
                      // !important to beat the consumer's own sx.
                      '& .MuiFormControl-root': {
                        margin: '0px !important',
                        fontSize: 'var(--ds-text-title) !important',
                      },
                      '& .MuiAutocomplete-root': {
                        height: `${ds.space.mul(0, 16)} !important`,
                        minHeight: `${ds.space.mul(0, 16)} !important`,
                        borderRadius: 'inherit !important',
                      },
                      '& .MuiInputBase-root, & .MuiOutlinedInput-root, & .MuiOutlinedInput-root.MuiInputBase-sizeSmall': {
                        height: `${ds.space.mul(0, 16)} !important`,
                        minHeight: `${ds.space.mul(0, 16)} !important`,
                        paddingTop: '0 !important',
                        paddingBottom: '0 !important',
                        borderRadius: 'inherit !important',
                        backgroundColor: 'transparent !important',
                      },
                      '& .MuiOutlinedInput-root input, & .MuiAutocomplete-input': {
                        height: `${ds.space.mul(0, 16)} !important`,
                        fontSize: 'var(--ds-text-body-lg) !important',
                        paddingTop: '0 !important',
                        paddingBottom: '0 !important',
                        paddingLeft: '0 !important',
                        boxSizing: 'border-box',
                      },

                      '& .MuiAutocomplete-input.MuiOutlinedInput-input.MuiInputBase-input': {
                        padding: '0 !important',
                      },
                      '& .MuiInputAdornment-positionStart': {
                        marginRight: '0 !important',
                      },
                      '& .MuiOutlinedInput-notchedOutline': {
                        border: showBorder ? 'inherit' : 'none !important',
                      },
                      '& li': {
                        paddingLeft: '0px !important',
                      },
                    }}
                  >
                    <ClusterDropdown
                      showStatusIndicator={true}
                      headerStyle={true}
                      showIndicator={true}
                      onChange={handleDropdownChange}
                      noLabel
                      onClusterDataLoaded={handleClusterData}
                      minWidth={ds.space.mul(0, 112)}
                      groupByCloudProvider
                      showPadding={true}
                      showMiddleEllipsis
                      isDisabled={Boolean(anchorActiveTab.disableDropdown)}
                      disableRouteChanges={setupLocked}
                    />
                  </Box>
                )}
                {anchorActiveTab.clusterDetailButton && (
                  <DsTooltip title='Go to Cluster Details' placement='bottom'>
                    <Link
                      href={
                        selectedCluster?.cloud_provider === 'K8s'
                          ? `/kubernetes/details/${selectedCluster?.value}#summary`
                          : selectedCluster?.cloud_provider === 'SelfHosted'
                          ? `/vm?accountId=${selectedCluster?.value}#summary`
                          : `/cloud-account/details/${selectedCluster?.value}#summary`
                      }
                      target='_blank'
                    >
                      <DsButton
                        id='cluster-detail-view'
                        tone='secondary'
                        size='md'
                        icon={<SafeIcon src={ExternalLinkIcon} alt='redirect' />}
                        iconPlacement='start'
                      >
                        detail view
                      </DsButton>
                    </Link>
                  </DsTooltip>
                )}
                {anchorActiveTab.showGroupingDropdown && (
                  <Select
                    id='app-group'
                    minWidth={ds.space.mul(0, 125)}
                    label=''
                    value={activeGroup.value?.trim() ? activeGroup.value : ''}
                    options={allAppGroupNames}
                    onChange={(next) => handleChangeGroup(next)}
                    loading={loading}
                    required={false}
                    clearable={false}
                  />
                )}
              </Box>
              <DsDivider orientation='vertical' sx={{ minHeight: ds.space.mul(0, 16), marginLeft: 0, marginRight: 0 }} />
              <Box sx={{ display: 'flex', flexDirection: 'row', gap: ds.space[2] }}>
                {!setupLocked && (
                  <Box sx={{ position: 'relative', display: 'inline-flex' }}>
                    <DsButton
                      composition='icon-only'
                      tone='secondary'
                      size='md'
                      tooltip='Product Updates'
                      tooltipPlacement='bottom'
                      tooltipDisableFlip
                      aria-label='Product Updates'
                      icon={<CampaignOutlinedIcon fontSize='small' />}
                      onClick={openProductUpdates}
                      data-testid='product-updates-trigger'
                    />
                    {productUpdates.unreadCount > 0 && (
                      <Box
                        aria-hidden
                        sx={{
                          position: 'absolute',
                          // Superscript: lift above the icon's top-right corner.
                          top: '-6px',
                          right: '-6px',
                          pointerEvents: 'none',
                        }}
                      >
                        <Chip
                          variant='count'
                          size='micro'
                          tone='critical'
                          solid
                          count={productUpdates.unreadCount}
                          // White ring so the count chip reads as a distinct superscript, not part of the icon.
                          sx={{ boxShadow: '0 0 0 1.5px var(--ds-background-100)' }}
                        />
                      </Box>
                    )}
                  </Box>
                )}
                {!setupLocked &&
                  (quietNotices.length > 0 ? (
                    <Box sx={{ position: 'relative', display: 'inline-flex' }}>
                      <DropdownMenu
                        align='end'
                        trigger={
                          <DsButton
                            composition='icon-only'
                            tone='secondary'
                            size='md'
                            tooltip='Notifications'
                            tooltipPlacement='bottom'
                            tooltipDisableFlip
                            aria-label='Notifications'
                            data-testid='header-notices-trigger'
                            icon={<SafeIcon alt='Notification Icon' src={NotificationOutlineIconDark} />}
                          />
                        }
                        items={quietNotices}
                      />
                      <Box aria-hidden sx={{ position: 'absolute', top: '-6px', right: '-6px', pointerEvents: 'none' }}>
                        <Chip
                          variant='count'
                          size='micro'
                          tone='warning'
                          solid
                          count={quietNotices.length}
                          sx={{ boxShadow: '0 0 0 1.5px var(--ds-background-100)' }}
                        />
                      </Box>
                    </Box>
                  ) : (
                    <DsButton
                      composition='icon-only'
                      tone='secondary'
                      size='md'
                      tooltip='Coming Soon'
                      tooltipPlacement='bottom'
                      tooltipDisableFlip
                      aria-label='Notifications'
                      icon={<SafeIcon alt='Notification Icon' src={NotificationOutlineIconDark} />}
                    />
                  ))}
                <Box className='headerHelpMenu'>
                  <DropdownMenu
                    align='end'
                    trigger={
                      <DsButton
                        composition='icon-only'
                        tone='secondary'
                        size='md'
                        tooltip='Help'
                        tooltipPlacement='bottom'
                        tooltipDisableFlip
                        aria-label='Help'
                        icon={<SafeIcon alt='Help Icon' src={HelpOutlineDarkIcon} />}
                      />
                    }
                    items={buildHelpMenuItems()}
                  />
                </Box>
              </Box>
            </Box>
          </Box>
        </Box>
      </Box>
      <CustomDrawer
        open={updatesDrawerOpen}
        onClose={() => setUpdatesDrawerOpen(false)}
        title='Product Updates'
        width='420px'
        resizable={false}
        variant='default'
      >
        <ProductUpdatesDrawerContent
          updates={productUpdates.updates}
          loading={productUpdates.loading}
          error={productUpdates.error}
          seenAt={updatesSeenSnapshot}
          onRequestClose={() => setUpdatesDrawerOpen(false)}
        />
      </CustomDrawer>
      <GuidesMenu open={guidesOpen} onClose={() => setGuidesOpen(false)} />
    </>
  );
};

export default Header1;
