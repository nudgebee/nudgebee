import { Box, Typography, Tabs, Tab, CircularProgress } from '@mui/material';
import { useRouter } from 'next/router';
import { withAccountGuard } from '@shared/AccountGuard';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ds } from 'src/utils/colors';
import apiKubernetes from '@api1/kubernetes';
import CollapsableCard from '@shared/widgets/CollapsableCard';
import InvestigateSidebar from '@components/k8s/investigate/InvestigateSidebar';
import { safeJSONParse, parseHttpResponseBodyMessage } from 'src/utils/common';
import { buildEventSubjectHref } from 'src/utils/eventSubjectLink';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import TicketIcon from '@assets/TicketIcon';
import Text from '@shared/format/Text';
import { Modal } from '@ui/Modal';
import WorkflowTemplatesModal from '@components/workflow/components/WorkflowTemplatesModal';
import AiGenerateWorkflowModal from '@components/workflow/components/AiGenerateWorkflowModal';
import RunAutomationMenu from '@components/workflow/components/RunAutomationMenu';
import { finishEventPageBuild, findWorkflowSavedBySession, parseConversationPollResult } from '@components/workflow/aiBuildSession';
import EventAutomationRunsList from '@components/workflow/components/EventAutomationRunsList';
import apiWorkflow from '@api1/workflow';
import { EditIcon } from '@assets';
import { getNubiIconUrl, useTenantBranding, getBrandTitle, toAssistantLabel, DEFAULT_TITLE } from '@hooks/useTenantBranding';
import { useNubiGlobalChat } from '@context/NubiGlobalChatContext';
import { Label } from '@ui/Label';
import Datetime from '@shared/format/Datetime';
import {
  describeResolution,
  describeActionKind,
  describeActionEffect,
  describeUndo,
  describeActionTitle,
  describeUndoTarget,
  describeChoiceTitle,
  cardOffersAction,
  readableStatusMessage,
  followupPoll,
} from '@components/k8s/investigate/resolutionStatus';
import EventRaisePrPanel from '@components/k8s/investigate/cards/EventRaisePrPanel';
import { ANNOTATIONS } from '@lib/annotationKeys';
import UndoConfirmDialog from '@components/k8s/investigate/UndoConfirmDialog';
import RecurrenceSince from '@components/k8s/investigate/RecurrenceSince';
import apiRecommendations from '@api1/recommendation';
import { hasReadAccess, hasWriteAccess } from '@lib/auth';
import InvestigateResolution from '@components/k8s/investigate/InvestigateResolution';
import RollbackActionDetail from '@components/k8s/investigate/RollbackActionDetail';
import { Card } from '@ui/Card';
import ArrowForwardRoundedIcon from '@mui/icons-material/ArrowForwardRounded';
import RefreshIcon from '@mui/icons-material/Refresh';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import PropTypes from 'prop-types';
import { Divider } from '@ui/Divider';
import { Link } from '@ui/Link';
// K8s card imports
import MemoryAllocationCard from '@components/k8s/investigate/cards/MemoryAllocationCard';
import NoisyNeighbourCard from '@components/k8s/investigate/cards/NoisyNeighbourCard';
import LastDeploymentCard, { foldRepeatedChanges } from '@components/k8s/investigate/cards/LastDeploymentCard';
import LogsCard from '@components/k8s/investigate/cards/LogsCard';
import AskAiCard from '@components/k8s/investigate/cards/AskAiCard';
import TracesCard, { isTracesCardId } from '@components/k8s/investigate/cards/TracesCard';
import ServiceMapCard from '@components/k8s/investigate/cards/ServiceMapCard';
import SVGImageCard from '@components/k8s/investigate/cards/SVGImageCard';
import PrometheusCPUUsageCard from '@components/k8s/investigate/cards/PrometheusCPUUsageCard';
import ApiFailureCard from '@components/k8s/investigate/cards/ApiFailureCard';
import PersistentVolumeUsageCard from '@components/k8s/investigate/cards/PersistentVolumeUsageCard';
import NodeVolumeUsageCard from '@components/k8s/investigate/cards/NodeVolumeUsageCard';
import SchedulingReport from '@components/k8s/investigate/cards/SchedulingReport';
import NodeAllocatableResources from '@components/k8s/investigate/cards/NodeAllocatableResources';
import ClusterMemoryRequestsSummary from '@components/k8s/investigate/cards/ClusterMemoryRequestsSummary';
import ApplicationMetricsCard from '@components/k8s/investigate/cards/ApplicationMetricsCard';
import DatabaseQueryResponse from '@components/k8s/investigate/cards/DatabaseQueryResponse';
import CorrespondingEvents from '@components/k8s/investigate/cards/CorrespondingEvents';
import { Skeleton } from '@ui/Skeleton';
import ConversationLoader from '@shared/ConversationLoader';
import CustomAction from '@components/k8s/investigate/cards/CustomAction';
import RCACard from '@components/k8s/investigate/cards/RCACard';
import { toast as snackbar } from '@ui/Toast';
import AnomalyCard from '@components/k8s/investigate/cards/AnomalyCard';
import PrometheusCard from '@components/k8s/investigate/cards/PrometheusCard';
import SLOConfigReport from '@components/k8s/investigate/cards/SLOConfigReport';
import apiIntegrations from '@api1/integrations';
import PVCDetails from '@components/k8s/investigate/cards/PVCDetails';
import { Button } from '@ui/Button';
import { Chip } from '@ui/Chip';
import TextEnricherDynamicCard from '@components/k8s/investigate/cards/TextEnricherDynamicCard';
import ShowingTableCard from '@components/k8s/investigate/cards/ShowingTableCard';
import HtmlEvidenceCard from '@components/k8s/investigate/cards/HtmlEvidenceCard';
import { AUTHORED_EVIDENCE_RENDERER, AUTHORED_HTML_EVIDENCE_RENDERER } from '@components/k8s/investigate/cards/authoredEvidence';
import { authoredGroupKey, planAuthoredGroups } from '@components/k8s/investigate/cards/authoredEvidenceGroups';
import GroupedEvidenceCard from '@components/k8s/investigate/cards/GroupedEvidenceCard';
import LLMResponseCard from '@components/k8s/investigate/cards/LLMResponseCard';
import WebhookEventDescription from '@components/k8s/investigate/cards/WebhookEventDescription';
import KnowledgeGraphCard from '@components/k8s/investigate/cards/KnowledgeGraphCard';
import DatadogError from '@components/k8s/investigate/cards/datadog/DatadogError';
import FeedbackVote from '@ui/FeedbackVote';
import apiAskNudgebee from '@api1/ask-nudgebee';
import SignozDatadogLogCard from '@components/k8s/investigate/cards/SignozDatadogLogCard';
import apiKubernetes1 from '@api1/kubernetes1';
import { SUBJECT_STATUS, SUBJECT_TYPE, RESOLVABLE_ALERT_KEYS, RCA_STATUS } from '@data/investigateConstants';
import ExecutePrometheus from '@components/k8s/investigate/cards/ExecutePrometheus';
import GithubReview from '@components/k8s/investigate/cards/GithubReview';
import GithubPRHistoryCard from '@components/k8s/investigate/cards/GithubPRHistoryCard';
import QueryMetricsCard from '@components/k8s/investigate/cards/QueryMetricsCard';
import ShowingObjectCard from '@components/k8s/investigate/cards/ShowingObjectCard';
import { useData } from '@context/DataContext';
import homeApi from '@api1/home';
import { transformClusters } from '@shared/layout/UpdateDataContext';
import { useRcaPolling } from '@hooks/useRcaPolling';
import { useCardGeneration } from '@hooks/useCardGeneration';
import { IoBookOutline } from 'react-icons/io5';
import KnowledgeBase from '@components/k8s/investigate/KnowledgeBase';
import { LuChartLine } from 'react-icons/lu';
import Chart from '@ui/Chart';
import { getDateString } from '@lib/datetime';
import TimelineCard from '@components/k8s/investigate/cards/TimelineCard';
import ImpactCard from '@components/k8s/investigate/cards/ImpactCard';
import UpdateEvent from '@components/events/UpdateEvent';
import EventClassifyModal from '@components/events/EventClassifyModal';
import { MdOutlineCategory } from 'react-icons/md';
import DatadogMonitorSearch from '@components/k8s/investigate/cards/DatadogMonitorSearch';
import SafeIcon from '@shared/icons/SafeIcon';
import RemediationPanel, { isRemediationPlan, runnableActionCount } from '@components/k8s/investigate/cards/RemediationPanel';
import RemediationLoopPanel from '@components/k8s/investigate/cards/RemediationLoopPanel';
import {
  PastFixes,
  SimilarIncidentsPanel,
  pastFixesOf,
  similarMatchCount,
  useSimilarIncidents,
} from '@components/k8s/investigate/cards/SimilarIncidents';
import RemediationResolutionCard from '@components/k8s/investigate/RemediationResolutionCard';
import { chosenOption, loopNeedsPoll, loopOf, pendingFor, planOptions } from '@components/k8s/investigate/remediationLoop';
import { describeAnalysisStage } from '@components/k8s/investigate/analysisStage';
import useRemediationRead, { remediationPanelsFor, remediationReadKeyFor, useStickyLoop } from '@components/k8s/investigate/useRemediationRead';
import { useFeatureAccess } from '@hooks/useFeatureAccess';
import { podDetailsFromEvidence } from '@components/k8s/investigate/podFacts';
import { placeByFinding } from '@components/k8s/investigate/cardOrder';
import { showsStoredRuleGraph } from '@components/k8s/investigate/storedRuleGraph';
import EventAlertControlsSection from '@components/k8s/investigate/EventAlertControlsSection';
// Cloud-specific card imports
import CloudTrailEventCard from '@components/cloudaccount/investigate/cards/CloudTrailEventCard';
import EventBridgeEventCard from '@components/cloudaccount/investigate/cards/EventBridgeEventCard';
import SpendTrendChartCard from '@components/k8s/investigate/cards/SpendTrendChartCard';
import SpendBreakdownChartCard from '@components/k8s/investigate/cards/SpendBreakdownChartCard';
import SpendAnomalyFactsCard from '@components/cloudaccount/investigate/cards/SpendAnomalyFactsCard';
import KnowledgeBaseCard from '@components/k8s/investigate/cards/KnowledgeBaseCard';
import CloudWatchAlarmEventCard from '@components/cloudaccount/investigate/cards/CloudWatchAlarmEventCard';
import CloudWatchLogCard from '@components/cloudaccount/investigate/cards/CloudWatchLogCard';
import CloudWatchMetricsCard from '@components/cloudaccount/investigate/cards/CloudWatchMetricsCard';
import PerformanceInsightsCard from '@components/cloudaccount/investigate/cards/PerformanceInsightsCard';
import ResourceCard from '@components/cloudaccount/investigate/cards/ResourceCard';
import CloudLog from '@components/cloudaccount/investigate/cards/CloudLog';
import CloudSsh from '@components/cloudaccount/investigate/cards/CloudSsh';
import CloudCli from '@components/cloudaccount/investigate/cards/CloudCli';
import CloudFoundryEvidenceCard, { CF_ACTION_TYPES } from '@components/cloudaccount/investigate/cards/CloudFoundryEvidenceCard';
import ThresholdSuggestionCard from '@components/cloudaccount/investigate/cards/ThresholdSuggestionCard';

const k8sAvailableCards = [
  SLOConfigReport,
  ThresholdSuggestionCard,
  MemoryAllocationCard,
  NoisyNeighbourCard,
  LogsCard,
  CorrespondingEvents,
  SVGImageCard,
  PrometheusCPUUsageCard,
  ApiFailureCard,
  PVCDetails,
  PersistentVolumeUsageCard,
  NodeVolumeUsageCard,
  SchedulingReport,
  NodeAllocatableResources,
  ClusterMemoryRequestsSummary,
  ApplicationMetricsCard,
  DatabaseQueryResponse,
  CustomAction,
  DatadogError,
];

const cloudAvailableCards = [
  AskAiCard,
  ThresholdSuggestionCard,
  CloudWatchMetricsCard,
  CloudWatchLogCard,
  CloudTrailEventCard,
  EventBridgeEventCard,
  CloudFoundryEvidenceCard,
  CustomAction,
  PrometheusCard,
  LogsCard,
  KnowledgeBaseCard,
  WebhookEventDescription,
  RCACard,
];

const K8S_TABLE_NAMES = [
  'Job pod events',
  'Job events',
  'Job information',
  'Alert labels',
  'Related Events',
  'related pods',
  'Possible Impacted APIs',
  'DaemonSet events',
  'HPA events',
  'Node events',
  'Node status details',
  'Pod events',
  'Pods running on the node',
  'StatefulSet events',
  // Cluster over-commitment cards. Matched as substrings, so these two cover
  // the CPU and memory variants and the truncated "(top 15)" title.
  'over-commitment',
  'requests by namespace',
  'Autoscaler status',
  // Control-plane-down alerts (KubeletDown, KubeSchedulerDown, …): one title per component.
  'Control plane health',
];

const CLOUD_TABLE_NAMES = [
  'Alert labels',
  'Spend Anomaly Summary',
  'Top Contributors to Spend Change',
  'Top Resources Contributing to Change',
  'Daily Spend Trend',
];

function TabPanel(props) {
  const { children, value, index, ...other } = props;

  return (
    <div role='tabpanel' hidden={value !== index} id={`simple-tabpanel-${index}`} aria-labelledby={`simple-tab-${index}`} {...other}>
      {value === index && <Box sx={{ p: ds.space[5] }}>{children}</Box>}
    </div>
  );
}

TabPanel.propTypes = {
  children: PropTypes.node,
  index: PropTypes.number.isRequired,
  value: PropTypes.number.isRequired,
};

function a11yProps(index) {
  return {
    id: `simple-tab-${index}`,
    'aria-controls': `simple-tabpanel-${index}`,
  };
}

const AIOrRcaCard = React.memo(({ option }) => {
  const ContentComponent = option?.getContentComponents?.()?.[0] ?? null;
  if (!ContentComponent) return null;
  return (
    <Box
      sx={{
        mb: ds.space[4],
      }}
    >
      <ContentComponent />
    </Box>
  );
});

AIOrRcaCard.displayName = 'AIOrRcaCard';

AIOrRcaCard.propTypes = {
  option: PropTypes.object,
};

// O(n log n) sort using Set.has() (O(1)) instead of Array.includes() (O(n)),
// and Schwartzian transform to instantiate each card class once instead of O(n log n) times.
function sortAvailableCards(cards, criticalCards, highCards, infoCards) {
  const toId = (c) => (typeof c === 'string' ? c : c.id);
  const criticalSet = new Set(criticalCards.map(toId));
  const highSet = new Set(highCards.map(toId));
  const infoSet = new Set(infoCards.map(toId));

  const getPriority = (cardId) => {
    if (criticalSet.has(cardId)) return 3;
    if (highSet.has(cardId)) return 2;
    if (infoSet.has(cardId)) return 1;
    return 0;
  };

  const prioritized = cards.map((C) => ({ C, priority: getPriority(new C().id) }));
  prioritized.sort((a, b) => b.priority - a.priority);
  return prioritized.map(({ C }) => C);
}

// Poll the event resolutions every 5s while any resolution (workflow run,
// resource-change fix, PR, etc.) is InProgress so status labels/buttons
// update without a manual page refresh.
const EVENT_RESOLUTIONS_POLL_INTERVAL_MS = 5000;
// After an automation is triggered the InProgress event_resolution row is created
// server-side asynchronously, so keep polling for a grace window even before any
// InProgress row shows up — otherwise a slow insert would never surface live.
const EVENT_RESOLUTIONS_POLL_GRACE_MS = 60000;

// A resolution (workflow run, deployment resource change, PR, etc.) is "live"
// while InProgress; used to decide whether to keep polling event resolutions
// for a status change.
// Name a past run the way the operator recognises it: the card that offered it, else the
// resolution type. card_id is the only link back to the action, and older rows predate it.
const REMEDIATION_TYPE_LABELS = {
  DeploymentChange: 'Workload change',
  PullRequest: 'Pull request',
  CommandExecution: 'Command',
  WorkflowExecution: 'Automation',
  Ticket: 'Ticket',
};

// A command run from the plan carries no card, and the generic "Command" says nothing about what was
// executed against the cluster — the command is the record. Trimmed only where it would run away
// with the row; the cap is generous because the operative part of a kubectl line is its tail
// (`--limits=memory=512Mi`), and cutting at a tweet-length ellipsis loses exactly that.
const COMMAND_SUMMARY_MAX = 140;
const commandSummary = (command) => {
  const text = String(command || '')
    .trim()
    .replace(/\s+/g, ' ');
  if (!text) return null;
  return text.length > COMMAND_SUMMARY_MAX ? `${text.slice(0, COMMAND_SUMMARY_MAX - 1)}…` : text;
};

const remediationRunLabel = (run, options = []) => {
  const data = typeof run?.data === 'string' ? safeJSONParse(run.data) : run?.data;
  const cardId = data?.data?.card_id;
  if (cardId) {
    // Named by what the run did, the same words as its row — the card's own title names the
    // evidence ("Deployment Changes"), which says nothing about what was run.
    const card = options.find((option) => option?.id === cardId);
    // The card is not on this event any more (rules change, evidence ages out); fall back to a
    // readable form of its id rather than showing the raw "MemoryAllocationCard".
    return describeActionTitle(
      cardId,
      card?.text ||
        cardId
          .replace(/_\d+$/, '')
          .replace(/Card$/, '')
          .replace(/([a-z])([A-Z])/g, '$1 $2')
    );
  }
  if (run?.type === 'CommandExecution') {
    const summary = commandSummary(run?.type_reference_id);
    if (summary) return summary;
  }
  return REMEDIATION_TYPE_LABELS[run?.type] || run?.type || 'Run';
};

// Stable identity for a task card; matches the React key the list renders with.
const getCardKey = (option) => option?.id || option?.text;

// A run in flight, or NudgeBee's follow-up check of one due or checking now (#40734).
const hasInProgressResolution = (resolutions) =>
  Array.isArray(resolutions) && (resolutions.some((r) => r?.status === 'InProgress') || followupPoll(resolutions).live);

const Investigate = () => {
  const router = useRouter();
  const { id, autoInvestigate: k8sAutoInvestigate = 'false' } = router.query;
  const { startGeneration, cancelGeneration } = useCardGeneration();
  const isMountedRef = useRef(true);
  // Latest-ref so card callbacks wired once (at card generation) always invoke
  // the current handleGenerateRCA closure instead of a stale render's row/state.
  // Assigned below, right after handleGenerateRCA is defined.
  const handleGenerateRCARef = useRef(null);
  const { selectedCluster, allCluster, setAllCluster } = useData();
  const { assistantName, baseTitle } = useTenantBranding();
  const { openWithContext: openNubiChat } = useNubiGlobalChat();

  // Mark unmounted
  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
    };
  }, []);

  const handleRcaStatusChange = useCallback((response, status) => {
    // Mutate the card in-place (arrow functions bind `this` at construction,
    // so cloning doesn't help) and return a new array so React sees the change.
    setMatchedOptions((prev) => {
      const card = prev.find((o) => o.id === 'RCACard');
      if (!card) return prev;

      if (status === RCA_STATUS.COMPLETED) {
        card.rcaData = {
          ...response,
          file_details: {},
          status: response.status,
          summary: response.summary,
          analysis: response.analysis,
          outdated: response.outdated,
          format_source: response.format_source,
          generated_at: response.generated_at,
        };
        card.insightData = card.insightData.filter((i) => i.message !== 'Postmortem is underway — check back shortly for results');
        card.insightData.push({ message: 'Postmortem is ready', severity: 'Info' });
      } else if (status === RCA_STATUS.FAILED) {
        card.rcaData = {
          ...response,
          status: response.status,
          status_reason: response.status_reason,
          analysis: response.analysis,
          generated_at: response.generated_at,
        };
        card.insightData = card.insightData.filter((i) => i.message !== 'Postmortem is underway — check back shortly for results');
        card.insightData.push({
          message: response.status_reason || 'Postmortem hit a snag — try re-triggering or check back later',
          severity: 'Error',
        });
      }

      card.refreshRenderId = (card.refreshRenderId || 0) + 1;
      return [...prev];
    });

    if (status === RCA_STATUS.COMPLETED) {
      snackbar.success('Postmortem is ready.');
    } else if (status === RCA_STATUS.FAILED) {
      snackbar.error('Postmortem failed. Try re-triggering it.');
    }
  }, []);
  const {
    isPolling: isRcaPolling,
    startPolling: startRcaPolling,
    stopPolling: stopRcaPolling,
  } = useRcaPolling(id, router.query.accountId, handleRcaStatusChange);

  // Ensure allCluster is loaded for source detection (ClusterDropdown may not be rendered)
  useEffect(() => {
    if (!allCluster || allCluster.length === 0) {
      homeApi
        .getCloudAccounts()
        .then((res) => {
          if (isMountedRef.current) setAllCluster(transformClusters(res));
        })
        .catch((err) => {
          console.error('Failed to load cloud accounts', err);
        });
    }
  }, []);

  // Determine source from account's cloud_provider
  // K8s clusters have cloud_provider === 'K8s', everything else is cloud
  const source = useMemo(() => {
    // Primary: derive from selectedCluster's cloud_provider
    if (selectedCluster?.cloud_provider) {
      return selectedCluster.cloud_provider.toUpperCase() === 'K8S' ? 'kubernetes' : 'cloud';
    }
    // Secondary: look up accountId in allCluster list
    const accountId = router.query.accountId;
    if (accountId && allCluster?.length > 0) {
      const account = allCluster.find((c) => c.value === accountId);
      if (account?.cloud_provider) {
        return account.cloud_provider.toUpperCase() === 'K8S' ? 'kubernetes' : 'cloud';
      }
    }
    // Fallback: query param for backward compat (redirects, external links)
    if (router.query.source === 'cloud' || router.query.source === 'cloud-account') return 'cloud';
    if (router.query.source === 'kubernetes') return 'kubernetes';
    return 'kubernetes';
  }, [selectedCluster?.cloud_provider, allCluster, router.query.accountId, router.query.source]);

  const isK8s = source === 'kubernetes';
  const isCloud = source === 'cloud';

  // Whether `source` above is an answer or its fallback. It defaults to 'kubernetes'
  // until the account list loads, so a cloud investigation reports isK8s on its first
  // renders. Consumers that would ask a backend the wrong question in the meantime --
  // ownership resolves the k8s or the cloud chain, and they are not interchangeable --
  // should wait for this rather than act on the default.
  const sourceKnown = useMemo(() => {
    if (selectedCluster?.cloud_provider) return true;
    const accountId = router.query.accountId;
    if (accountId && allCluster?.length > 0 && allCluster.find((c) => c.value === accountId)?.cloud_provider) return true;
    return ['cloud', 'cloud-account', 'kubernetes'].includes(router.query.source);
  }, [selectedCluster?.cloud_provider, allCluster, router.query.accountId, router.query.source]);

  const [row, setRow] = useState({});
  // Whether the Remediation tab's "Stop this alert" section rendered.
  const [hasAlertControls, setHasAlertControls] = useState(false);
  // The remediation loop's "More actions" menu opens the mute dialog and the automation menu the tab shows when the
  // loop is off: each request is a counter the component opens on.
  const [loopMuteRequest, setLoopMuteRequest] = useState(0);
  const [loopCanMute, setLoopCanMute] = useState(false);
  const [loopAutomationRequest, setLoopAutomationRequest] = useState(0);
  const [queryParam, setQueryParam] = useState({
    aggregationKey: '',
    serviceKey: '',
    id: '',
    start_at: '',
  });
  const [othersData, setOthersData] = useState([]);
  const [podDetails, setPodDetails] = useState({});
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [matchedOptions, setMatchedOptions] = useState([]);
  const [currentInvestigation, setCurrentInvestigation] = useState(null);
  const [isTroubleshootFormOpen, setIsTroubleshootFormOpen] = useState(false);
  const [isRenderInvestigationCard, setIsRenderInvestigationCard] = useState(false);
  // Keyed by card id, not list position: cards are appended and removed while the
  // page is open, and a positional key hands one card's open state to its neighbour.
  const [openCardKey, setOpenCardKey] = useState(null);
  const [collapsedObj, setCollapsedObj] = useState({});
  const [generateRcaVisible, setGenerateRcaVisible] = useState(false);
  const [ticketData, setTicketData] = useState({ id: '', url: '' });
  const [sentFeedback, setSentFeedback] = useState({});
  const [alertLabels, setAlertLabels] = useState({});
  const [tabValue, setTabValue] = useState(1);
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);
  const [openResolveComponentId, setOpenResolveComponentId] = useState(null);
  const [isGeneratingCards, setIsGeneratingCards] = useState(false);
  const [alertRules, setAlertRules] = useState([]);
  // K8s-only state
  const [showDemoMessage, setShowDemoMessage] = useState(false);
  const [openKB, setOpenKB] = useState(false);
  const [showTrendChart, setShowTrendChart] = useState(false);
  const [trendChartData, setTrendChartData] = useState({ data: [], labels: [] });
  const [isTrendChartLoading, setIsTrendChartLoading] = useState(false);
  const [isUpdateEvent, setIsUpdateEvent] = useState(false);
  const [isClassifyModalOpen, setIsClassifyModalOpen] = useState(false);
  const [eventResolutions, setEventResolutions] = useState([]);
  const [knowledgeBase, setKnowledgeBase] = useState([]);
  const [kbLoading, setKbLoading] = useState(false);
  const [showTemplatesModal, setShowTemplatesModal] = useState(false);
  const [showAiGenerateModal, setShowAiGenerateModal] = useState(false);
  const [aiGenerateLoading, setAiGenerateLoading] = useState(false);
  // Bumped when an AI build saves an automation, so the Automations dropdown refetches its list.
  const [automationListRefreshKey, setAutomationListRefreshKey] = useState(0);
  // An automation the AI window's Run now hands to the dropdown's run dialog (tagged to this event).
  const [automationRunRequest, setAutomationRunRequest] = useState(null);
  // One activation per build session: polls can overlap while the first one is still activating.
  const aiBuildActivationsRef = useRef(new Map());

  // Build event context for workflow template pre-fill
  const eventContextForTemplate = useMemo(() => {
    if (!row?.source) return {};
    const ctx = {};
    const labels = row.labels || {};
    const accountId = router.query.accountId;
    if (accountId) {
      ctx.account_id = accountId;
    }
    const src = row.source;
    if (src === 'prometheus' || src === 'kubernetes_api_server') {
      // K8s events
      if (row.subject_namespace) {
        ctx.namespace = row.subject_namespace;
      }
      if (row.subject_owner) {
        ctx.deployment = row.subject_owner;
      }
      if (row.subject_node) {
        ctx.node_name = row.subject_node;
      }
      if (labels.container) {
        ctx.container = labels.container;
      }
      if (row.subject_type === 'job' && row.subject_name) {
        ctx.job_name = row.subject_name;
      }
      if (row.subject_type === 'persistentvolumeclaim' && row.subject_name) {
        ctx.pvc_name = row.subject_name;
      }
    } else if (src === 'AWS_CloudWatch_Alarm' || src === 'AWS_EventBridge') {
      if (row.subject_name) {
        ctx.instance_id = row.subject_name;
        ctx.db_instance_id = row.subject_name;
        ctx.asg_name = row.subject_name;
      }
      ctx.region = labels.aws_region || row.subject_node || '';
    } else if (src === 'Azure_Monitor_Alert' || src === 'azure_monitor_webhook') {
      if (labels.resource_name) {
        ctx.vm_name = labels.resource_name;
        ctx.app_name = labels.resource_name;
        ctx.disk_name = labels.resource_name;
      }
      if (row.subject_node) {
        ctx.resource_group = row.subject_node;
      }
      ctx.region = labels.resource_region || '';
    } else if (src === 'GCP_Metric_Alert' || src === 'gcp_monitoring_webhook') {
      ctx.project = labels.gcp_project_id || '';
      ctx.zone = labels.resource_location || '';
      ctx.region = labels.gcp_region || '';
      if (labels.resource_name) {
        ctx.instance_name = labels.resource_name;
        ctx.disk_name = labels.resource_name;
      }
    }

    // Generic fallback: pick up common fields from labels/row for forwarded alerts
    // (e.g. PagerDuty, OpsGenie webhooks forwarding K8s or cloud alerts)
    if (!ctx.namespace && (row.subject_namespace || labels.namespace)) {
      ctx.namespace = row.subject_namespace || labels.namespace;
    }
    if (!ctx.deployment && (row.subject_owner || labels.deployment)) {
      ctx.deployment = row.subject_owner || labels.deployment;
    }
    if (!ctx.node_name && (labels.node || row.subject_node)) {
      ctx.node_name = labels.node || row.subject_node;
    }
    if (!ctx.container && labels.container) {
      ctx.container = labels.container;
    }
    if (!ctx.pvc_name && labels.persistentvolumeclaim) {
      ctx.pvc_name = labels.persistentvolumeclaim;
    }
    if (!ctx.job_name && labels.job_name) {
      ctx.job_name = labels.job_name;
    }

    // Include the event ID so the workflow trigger can link back to this event
    if (id) {
      ctx._event_id = id;
    }

    return ctx;
  }, [row, router.query.accountId, id]);

  const templateAlertName = useMemo(() => {
    if (!row?.source) return '';
    return row.labels?.alertname || row.aggregation_key || '';
  }, [row]);

  const handleAiGenerateWorkflow = useCallback(
    async (query) => {
      const accountId = router.query.accountId;
      if (!accountId || !query.trim()) {
        return;
      }
      setAiGenerateLoading(true);
      try {
        const response = await apiWorkflow.aiGenerateWorkflow(accountId, query);
        const aiData = response?.data?.ai_generate_workflow?.data;
        if (aiData?.response && aiData.response.length > 0) {
          sessionStorage.setItem('aiGeneratedWorkflow', aiData.response[0]);
          if (aiData.conversation_id) {
            sessionStorage.setItem('aiConversationId', aiData.conversation_id);
          }
          if (aiData.session_id) {
            sessionStorage.setItem('aiSessionId', aiData.session_id);
          }
          sessionStorage.setItem('aiInitialQuery', query);
          router.push(`/automation/new?accountId=${accountId}&loadFromAI=true`);
          setShowAiGenerateModal(false);
        } else {
          snackbar.error('No automation data returned from AI');
        }
      } catch (error) {
        console.error('Error generating workflow:', error);
        snackbar.error('Failed to generate automation');
      } finally {
        setAiGenerateLoading(false);
      }
    },
    [router]
  );

  const handleGenerateWorkflowAsync = useCallback(
    async (query) => {
      const accountId = router.query.accountId;
      if (!accountId || !query.trim()) {
        return null;
      }
      try {
        // Source "Automation" makes the builder save the automation server-side, as the Automations list does.
        const response = await apiWorkflow.aiGenerateWorkflow(
          accountId,
          query,
          undefined,
          undefined,
          undefined,
          true,
          undefined,
          undefined,
          'Automation'
        );
        const aiData = response?.data?.ai_generate_workflow?.data;
        if (aiData?.session_id) {
          sessionStorage.setItem('aiInitialQuery', query);
          return { sessionId: aiData.session_id, conversationId: aiData.conversation_id || '' };
        }
        return null;
      } catch (error) {
        console.error('Error starting async workflow generation:', error);
        return null;
      }
    },
    [router]
  );

  const handlePollWorkflowConversation = useCallback(
    async (sessionId) => {
      const accountId = router.query.accountId;
      if (!accountId) {
        return null;
      }
      try {
        const response = await apiAskNudgebee.getLlmConversation({ sessionId, accountId });
        const conversation = response?.data?.data?.llm_conversations?.[0];
        if (!conversation) {
          return null;
        }
        const result = parseConversationPollResult(conversation);
        if (result?.status !== 'COMPLETED') {
          return result;
        }
        // An automation built from an event is made ready to run here: saved (server-side), live v1, ACTIVE.
        return await finishEventPageBuild(accountId, sessionId, result, aiBuildActivationsRef.current, () =>
          setAutomationListRefreshKey((n) => n + 1)
        );
      } catch (error) {
        console.error('Error polling workflow conversation:', error);
        return null;
      }
    },
    [router]
  );

  const handleApproveOrRespondWorkflow = useCallback(
    async (query, conversationId, sessionId, messageId, agentId) => {
      const accountId = router.query.accountId;
      if (!accountId) {
        return;
      }
      await apiWorkflow.aiGenerateWorkflow(accountId, query, conversationId, sessionId, undefined, true, messageId, agentId, 'Automation');
    },
    [router]
  );

  // Open in Editor opens the automation the build saved, not an unsaved canvas.
  const handleWorkflowCompleted = useCallback(
    async (_workflowJson, _conversationId, sessionId) => {
      const accountId = router.query.accountId;
      setShowAiGenerateModal(false);
      const saved = await findWorkflowSavedBySession(accountId, sessionId);
      router.push(saved?.id ? `/automation/${saved.id}?accountId=${accountId}` : `/automation?accountId=${accountId}`);
    },
    [router]
  );

  const clearAutomationRunRequest = useCallback(() => setAutomationRunRequest(null), []);

  const handleRunBuiltWorkflow = useCallback((savedWorkflow) => {
    setShowAiGenerateModal(false);
    setAutomationRunRequest({ workflow: savedWorkflow, key: Date.now() });
  }, []);

  const handleOpenKB = async () => {
    if (!row?.aggregation_key) {
      snackbar.info('No data available!');
      return;
    }
    setKbLoading(true);
    try {
      const res = await apiKubernetes.getKnowledgeBase(row.aggregation_key);
      if (res?.data && res.data.length > 0) {
        setKnowledgeBase(res.data);
        setOpenKB(true);
      } else {
        snackbar.info('No data Available!');
      }
    } catch (err) {
      console.error('Failed to load knowledge base', err);
      snackbar.error('Failed to fetch data!');
    } finally {
      setKbLoading(false);
    }
  };

  const handleCloseKB = () => {
    setOpenKB(false);
    setKnowledgeBase([]);
  };

  const handleTabChange = (_event, newValue) => {
    setOpenCardKey((prevOpenCardKey) => {
      if (prevOpenCardKey !== null) {
        setCollapsedObj((prevCollapsedObj) => ({
          ...prevCollapsedObj,
          [prevOpenCardKey]: false,
        }));
      }
      return null;
    });
    setTabValue(Number(newValue));
  };

  // K8s: show demo message based on cluster attrs
  useEffect(() => {
    if (isK8s) {
      const cloudAccountAttrs = Array.isArray(selectedCluster?.cloud_account_attrs) ? selectedCluster.cloud_account_attrs : [];
      const findShowInvestigationButton = cloudAccountAttrs.find((g) => g.name == 'show_investigation_button');
      setShowDemoMessage(findShowInvestigationButton?.value == 'true' && k8sAutoInvestigate === 'false');
    } else {
      // Cloud: always show investigation cards directly
      setShowDemoMessage(false);
    }
  }, [selectedCluster, isK8s]);

  // Once the reader has picked a tab or opened a card, the page stops choosing the tab for them:
  // the switch to the analysis when it is ready used to move the screen under someone already
  // reading the evidence.
  const readerChoseViewRef = useRef(false);

  const hasAskAiTab = matchedOptions.some((option) => option?.id === 'AskAiCard');

  useEffect(() => {
    if (readerChoseViewRef.current) return;
    if (currentInvestigation) {
      setTabValue(1);
    } else if (hasAskAiTab) {
      const timer = setTimeout(() => {
        if (!readerChoseViewRef.current) setTabValue(0);
      }, 2000);
      return () => clearTimeout(timer);
    }
  }, [currentInvestigation, hasAskAiTab]);

  useEffect(() => {
    let cancelled = false;
    setAlertRules([]);
    apiKubernetes1
      .getAllEventRuleNames({
        accountId: router.query.accountId,
      })
      .then((res) => {
        if (!cancelled && isMountedRef.current) setAlertRules(res?.data?.event_rules?.map((d) => d.alert) || []);
      })
      .catch((err) => {
        if (!cancelled) console.error('Failed to load alert rules', err);
      });
    return () => {
      cancelled = true;
    };
  }, [router.query.accountId]);

  const handleCardDataUpdate = useCallback(
    async (updatedCard) => {
      setMatchedOptions((prevOptions) => prevOptions.map((option) => (option.id === updatedCard.id ? updatedCard : option)));

      if (isK8s) {
        const card = new GithubReview(updatedCard, row);
        if (await card.canRenderContent()) {
          setMatchedOptions((prevOptions) => {
            const exists = prevOptions.some((option) => option.id === card.id);
            if (exists) {
              return prevOptions.map((option) => (option.id === card.id ? card : option));
            }
            return [...prevOptions, card];
          });
        }
      }
    },
    [isK8s, row]
  );

  const removeCardFromMatched = useCallback((cardToRemove) => {
    setMatchedOptions((prevOptions) => prevOptions.filter((card) => card.id !== cardToRemove.id));
  }, []);

  async function loadData(eventId) {
    setLoading(true);
    let response;
    try {
      response = await apiKubernetes.resolveEventRecord(eventId, router.query.accountId);
    } catch (error) {
      console.error('Failed to load investigation data', error);
      snackbar.error('Failed to load investigation data.');
      if (loadedEventIdRef.current === eventId) {
        // only reset if this call set it
        loadedEventIdRef.current = null;
      }
      return;
    } finally {
      setLoading(false);
    }
    const result = response?.data?.events;
    let data = result?.[0] ?? {};
    if (Array.isArray(data.evidences)) {
      data.evidences = data.evidences.filter((item) => item !== null);
    }

    // Cloud: also set labels from data.labels directly
    if (data.labels) {
      setAlertLabels(data.labels);
    }

    const processAlertLabels = (evidence) => {
      if (evidence.type === 'table' && evidence.data?.table_name === '*Alert labels*') {
        setAlertLabels(Object.fromEntries(evidence.data.rows));
        if (data.subject_name === SUBJECT_STATUS.UNRESOLVED) {
          for (const row of evidence.data.rows) {
            if (row[0] === SUBJECT_TYPE.POD) {
              data.subject_name = row[1];
              data.subject_type = SUBJECT_TYPE.POD;
              break;
            }
          }
        }
      }
    };

    // Process all evidences
    for (const e of data.evidences ?? []) {
      if (isCloud && data.labels) {
        // Cloud: skip processAlertLabels if data.labels already set
      } else {
        processAlertLabels(e);
      }
    }

    // Same batch as setRow, so no commit shows the row with the loading flag off. Only when the
    // event changes: the card effect keys on row.id, so a same-id reload (Update event) would set
    // the flag with nothing to clear it.
    if (data.id && data.id !== row?.id) setIsGeneratingCards(true);
    setRow(data);

    if (result) {
      setQueryParam({
        aggregationKey: result[0]?.aggregation_key,
        serviceKey: result[0]?.service_key,
        id: result[0]?.id,
        start_at: result[0]?.starts_at,
      });
      const autoInvestigateHash = k8sAutoInvestigate === 'true' ? `&autoInvestigate=${k8sAutoInvestigate}` : '';
      // Keep the hash: a link from a Slack post names the cited step there (#task-<id>).
      const hash = typeof window === 'undefined' ? '' : window.location.hash;
      router.push(`/investigate?id=${eventId}&accountId=${result[0]?.cloud_account_id}${autoInvestigateHash}${hash}`, undefined, {
        shallow: true,
      });
    }
  }

  const loadedEventIdRef = useRef(null);
  // A boolean, not the length: the header dropdown re-sets allCluster with the demo account
  // appended, and a changed length re-ran the whole load while the first one was in flight.
  const hasClusters = allCluster?.length > 0;

  useEffect(() => {
    if (!id || !hasClusters) return;

    // Skip reload if we already loaded this event (URL rewrite just added accountId)
    if (String(loadedEventIdRef.current) === String(id) && router.query.accountId) return;

    let cancelled = false;
    resetState();
    loadData(id);
    apiRecommendations
      .listEventResolutions(id)
      .then((resolutions) => {
        // Only mark this id "loaded" once the fetch actually lands uncancelled —
        // setting it synchronously up front let React StrictMode's dev-mode
        // double-invoke poison the guard above: its throwaway first pass would
        // set the ref before the real second pass ran, so the second pass's
        // early-return skipped this call entirely and the first pass's own
        // result was then discarded by its `cancelled` cleanup, leaving
        // eventResolutions permanently empty.
        if (cancelled) return;
        loadedEventIdRef.current = id;
        if (isMountedRef.current) setEventResolutions(resolutions);
      })
      .catch((err) => {
        if (!cancelled) console.error('Failed to load event resolutions', err);
      });
    return () => {
      cancelled = true;
    };
  }, [id, k8sAutoInvestigate, router.query.accountId, hasClusters]);

  // ── Live workflow-resolution status ──
  // The "Workflow Resolution Status" button reads from `eventResolutions`, which
  // is otherwise fetched only on mount. When an automation is run for this event
  // a WorkflowExecution resolution is created InProgress server-side and flips to
  // a terminal status when the run finishes — neither transition was visible
  // without a manual refresh. Poll the resolutions every 5s while a run is live
  // (or just after a trigger) so the button reflects the real status.
  const resolutionsPollActiveRef = useRef(false);
  const resolutionsPollTimeoutRef = useRef(null);
  const resolutionsPollDeadlineRef = useRef(0);
  // Guards against overlapping fetches: a rapid tab hide/show while a request is
  // in flight can otherwise let the visibilitychange resume spawn a second loop.
  const resolutionsFetchingRef = useRef(false);

  const refetchEventResolutions = useCallback(async () => {
    if (!id) return null;
    try {
      const resolutions = await apiRecommendations.listEventResolutions(id);
      if (isMountedRef.current) setEventResolutions(resolutions);
      return resolutions;
    } catch (err) {
      console.error('Failed to refresh event resolutions:', err);
      return null;
    }
  }, [id]);

  // Recursive setTimeout (not setInterval) so requests never overlap; the next
  // tick is scheduled only after the current fetch settles and only while a run
  // is still live or within the post-trigger grace window.
  const pollResolutions = useCallback(async () => {
    resolutionsPollTimeoutRef.current = null; // this scheduled tick has fired
    if (!resolutionsPollActiveRef.current || !isMountedRef.current) return;
    if (document.hidden) return; // paused; visibilitychange resumes us
    if (resolutionsFetchingRef.current) return; // a fetch is already in flight
    resolutionsFetchingRef.current = true;
    try {
      const resolutions = await refetchEventResolutions();
      if (!resolutionsPollActiveRef.current || !isMountedRef.current || document.hidden) return;
      const withinGrace = Date.now() < resolutionsPollDeadlineRef.current;
      if (hasInProgressResolution(resolutions) || withinGrace) {
        resolutionsPollTimeoutRef.current = setTimeout(pollResolutions, EVENT_RESOLUTIONS_POLL_INTERVAL_MS);
      } else {
        resolutionsPollActiveRef.current = false;
      }
    } finally {
      resolutionsFetchingRef.current = false;
    }
  }, [refetchEventResolutions]);

  // Idempotent: starts the loop with an immediate tick if it isn't already running.
  const startResolutionsPoll = useCallback(() => {
    if (resolutionsPollActiveRef.current) return;
    resolutionsPollActiveRef.current = true;
    pollResolutions();
  }, [pollResolutions]);

  // Bumped on every trigger so the in-card runs list refetches; that list polls
  // itself only while a run is unfinished, so a fresh run needs this nudge.
  const [automationRunsRefreshKey, setAutomationRunsRefreshKey] = useState(0);

  // Called by RunAutomationMenu after a successful trigger. Open a grace window
  // (the InProgress row may not exist yet) and start polling so the new run's
  // status surfaces live.
  const handleAutomationTriggered = useCallback(() => {
    resolutionsPollDeadlineRef.current = Date.now() + EVENT_RESOLUTIONS_POLL_GRACE_MS;
    startResolutionsPoll();
    setAutomationRunsRefreshKey((n) => n + 1);
  }, [startResolutionsPoll]);

  // Loading the page on an event whose workflow is already InProgress (e.g.
  // triggered earlier or from the listing page) should poll too.
  useEffect(() => {
    if (hasInProgressResolution(eventResolutions)) startResolutionsPoll();
  }, [eventResolutions, startResolutionsPoll]);

  // A follow-up check waiting for the re-check it asked for: poll again when that is due, not until then.
  useEffect(() => {
    const { wakeAt } = followupPoll(eventResolutions);
    if (!wakeAt) return undefined;
    const timer = setTimeout(startResolutionsPoll, Math.max(wakeAt - Date.now(), 0) + 5000);
    return () => clearTimeout(timer);
  }, [eventResolutions, startResolutionsPoll]);

  // The Raise-PR panel dispatches this after a successful apply. The PR
  // event_resolution row is inserted server-side asynchronously, so open the
  // grace window and poll so the "PR raised" banner surfaces without a reload.
  useEffect(() => {
    const onChanged = () => handleAutomationTriggered();
    window.addEventListener('nb:event-resolution-changed', onChanged);
    return () => window.removeEventListener('nb:event-resolution-changed', onChanged);
  }, [handleAutomationTriggered]);

  // The code-fix pull request to surface as a banner at the top of the analysis.
  // Prefer a resolution that's still active or succeeded over one that
  // failed/closed, so a stale failure never hides a working attempt (same
  // tiering as getResolutionForCard); within each tier prefer one with an
  // actual PR link. Rows are ordered updated_at desc, so falling back to the
  // first entry is the newest attempt in that tier.
  // Scoped to AskAiCard specifically (same card_id match — plus the legacy
  // provider-based fallback for resolutions predating card_id — used by
  // getResolutionForCard) so a PR raised from a different card (e.g.
  // MemoryAllocationCard) never gets shown under this "code fix" banner.
  const raisedPrResolution = useMemo(() => {
    const isAskAiCard = (r) => {
      const d = typeof r?.data === 'string' ? safeJSONParse(r.data) : r?.data;
      const input = d?.data;
      if (input?.card_id) return input.card_id === 'AskAiCard';
      return d?.provider === 'git' || d?.provider === 'github' || d?.provider === 'gitlab';
    };
    const prs = eventResolutions.filter((r) => r?.type === 'PullRequest' && isAskAiCard(r));
    if (prs.length === 0) return null;
    const withLink = (list) => list.find((r) => typeof r?.type_reference_id === 'string' && /^https?:\/\//.test(r.type_reference_id));
    const notFailed = prs.filter((r) => r?.status !== 'Failed');
    return withLink(notFailed) || notFailed[0] || withLink(prs) || prs[0];
  }, [eventResolutions, matchedOptions]);

  // Pause polling when the tab is hidden; resume on return if a run is still live.
  useEffect(() => {
    const onVisibility = () => {
      if (!document.hidden && resolutionsPollActiveRef.current && !resolutionsPollTimeoutRef.current) {
        pollResolutions();
      }
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      document.removeEventListener('visibilitychange', onVisibility);
      resolutionsPollActiveRef.current = false;
      if (resolutionsPollTimeoutRef.current) {
        clearTimeout(resolutionsPollTimeoutRef.current);
        resolutionsPollTimeoutRef.current = null;
      }
    };
  }, [pollResolutions]);

  // Show/hide investigation cards based on demo message
  useEffect(() => {
    setIsRenderInvestigationCard(!showDemoMessage);
  }, [showDemoMessage]);

  useEffect(() => {
    let cancelled = false;
    if (row.id) {
      // Resolve the account id from the loaded event row. K8s events carry no
      // accountId in the URL, so gating on router.query.accountId alone skipped
      // this fetch and hid the "Triggered for this event" list for them.
      const eventAccountId = row.cloud_account_id || router.query.accountId;

      apiAskNudgebee
        .getOwnFeedbackForSessionId({
          cloud_account_id: eventAccountId,
          session_id: row.id,
        })
        .then((res) => {
          if (cancelled || !isMountedRef.current) return;
          const response = res?.data?.data?.ai_list_own_conversation_feedback?.rows ?? [];
          if (response.length == 1) {
            setSentFeedback({
              submitted: true,
              isPositive: response[0].useful === true,
              message: response[0].additional_notes ?? '',
            });
          } else {
            // No feedback for this response — clear any stale highlight a reused
            // component instance may still be holding (issue #32906).
            setSentFeedback({});
          }
        })
        .catch((err) => {
          if (!cancelled) console.error('Failed to load feedback for session', err);
        });

      if (row?.fingerprint) {
        getTicketData();
      }
    }
    return () => {
      cancelled = true;
    };
  }, [row.id]);

  function getTicketData() {
    apiIntegrations
      .getTicketByReferenceId(row?.fingerprint)
      .then((response) => {
        if (!isMountedRef.current) return;
        const jiraData = response?.data || [];
        if (jiraData.length > 0) {
          setTicketData({ ticket_id: response.data[0]?.ticket_id, url: response.data[0]?.url });
        } else {
          setTicketData({ ticket_id: '', url: '' });
        }
      })
      .catch((err) => {
        console.error('Failed to load linked ticket', err);
      });
  }

  useEffect(() => {
    const { isCancelled: isGenCancelled, trackTimeout, safeSetState, safeDelay } = startGeneration();
    // The flag drives the Evidence tab's count and loader, so it must clear even when a
    // request in buildEvidenceCards throws: try/finally, not a reset at the end of the body.
    async function renderEvidenceCardAndRecommendations() {
      setIsGeneratingCards(true);
      try {
        await buildEvidenceCards();
      } finally {
        trackTimeout(() => {
          safeSetState(setCurrentInvestigation, null);
          safeSetState(setIsGeneratingCards, false);
        }, 1);
      }
    }
    async function buildEvidenceCards() {
      const result = (row?.evidences ?? []).filter((g) => g != null);
      const repeatedChanges = foldRepeatedChanges(result);
      const criticalCards = [];
      const highCards = [];
      const infoCards = [];

      const dynamicCards = isCloud ? [] : [new AskAiCard(), new RCACard()];

      // K8s: Prometheus event graph
      let eventGraphCard = null;
      if (isK8s && row.source === 'prometheus' && row?.labels?.alertname) {
        const response = await apiKubernetes1.getEventRules(
          {
            accountId: row.cloud_account_id,
            source: 'prometheus',
            searchByName: row.labels.alertname,
          },
          1,
          0
        );
        const query = response?.data?.event_rules?.[0]?.expr;
        if (query) {
          const card = new ExecutePrometheus(
            {
              additional_info: { title: 'Event Graph (Prometheus Graph)' },
              data: [{ query: query }],
            },
            row
          );
          if (await card.canRenderContent()) {
            dynamicCards.push(card);
            eventGraphCard = card;
          }
        }
      }

      // The incident card leads: it answers "what is this and what caused it", which is
      // the question the page is opened to answer. The timeline is supporting evidence.
      // A whole cloud account (a spend anomaly) is never on the service map, so there the
      // card could only ever say the impact is unknown.
      if (row.subject_type !== SUBJECT_TYPE.CLOUD_ACCOUNT) {
        const impactCard = new ImpactCard(row);
        if (await impactCard.canRenderContent()) {
          dynamicCards.push(impactCard);
        }
      }

      const card = new TimelineCard(row);
      if (await card.canRenderContent()) {
        dynamicCards.push(card);
      }

      // Cloud: severity-based evidence processing
      if (isCloud) {
        const criticalEvidence = result.filter((evidence) => evidence.insight?.some((insight) => insight.severity === 'Critical'));
        const highEvidence = result.filter((evidence) => evidence.insight?.some((insight) => insight.severity === 'High'));
        const infoEvidence = result.filter((evidence) => evidence.insight?.some((insight) => insight.severity === 'Info'));

        function processEvidence(evidenceList, cardArray) {
          for (const d of evidenceList) {
            if (d.type === 'json' && d.data) {
              try {
                const jsonData = JSON.parse(d.data);
                switch (jsonData.name) {
                  case 'container_metric':
                  case 'node_metric':
                  case 'pod_metric':
                  case 'node_request_memory_metric':
                    cardArray.push('MemoryAllocationCard');
                    break;
                  case 'noisy_neighbours':
                    cardArray.push('NoisyNeighbourCard');
                    break;
                  case 'api_traces_enricher':
                    cardArray.push('TracesCard');
                    break;
                }
              } catch (err) {
                console.error('JSON parse error:', err);
              }
            } else if (d.type === 'diff') {
              cardArray.push('LastDeploymentCard');
            }
          }
        }

        processEvidence(criticalEvidence, criticalCards);
        processEvidence(highEvidence, highCards);
        processEvidence(infoEvidence, infoCards);
      }

      // Evidence an automation wrote (events.add_evidence). One dispatch key
      // for every type it offers, switching on the element's own `type` from
      // here — the author picks the type, and api-server refuses one this
      // block cannot draw, so a saved card always appears. Only markdown goes
      // to the markdown card: a type this block does not know is skipped
      // rather than drawn into the page as markdown. An html card (an alert
      // email as sent) has its own key, and is drawn only inside
      // HtmlEvidenceFrame's sandbox.
      const authoredCardFor = async (d, i) => {
        const key = d?.additional_info?.actual_action_name;
        let card;
        if (key === AUTHORED_EVIDENCE_RENDERER) {
          if (d.type === 'json') card = new ShowingObjectCard(d, row, i);
          else if (d.type === 'table') card = new ShowingTableCard(d, i);
          else if (d.type === 'markdown') card = new TextEnricherDynamicCard(d, i);
        } else if (key === AUTHORED_HTML_EVIDENCE_RENDERER) {
          card = new HtmlEvidenceCard(d, i);
        }
        return card && (await card.canRenderContent()) ? card : null;
      };
      // Cards an automation wrote as views of one thing (same group) become one
      // card with a switch, placed where the group's first card was.
      const authoredGroups = planAuthoredGroups(result);

      for (let i = 0; i < result.length; i++) {
        if (isGenCancelled()) break;
        if (authoredGroups.laterMember.has(i)) continue;
        const d = result[i];
        if (authoredGroups.firstOf.has(i)) {
          const members = [];
          for (const index of authoredGroups.firstOf.get(i)) {
            const card = await authoredCardFor(result[index], index);
            if (card) members.push({ card, evidence: result[index] });
          }
          // One card left (the others drew nothing) is shown on its own; either way
          // the card goes through the same severity sorting as any other.
          const card = members.length > 1 ? new GroupedEvidenceCard(members, row, authoredGroupKey(d)) : members[0]?.card;
          if (card) {
            dynamicCards.push(card);
            if (isCloud) {
              const severity = members.length > 1 ? card.severity() : members[0].evidence?.additional_info?.severity;
              if (severity === 'Critical') criticalCards.push(card);
              else if (severity === 'High') highCards.push(card);
              else if (severity === 'Info') infoCards.push(card);
            }
          }
          continue;
        }
        const actionType =
          d?.additional_info?.actual_action_name || d?.additional_info?.action_name || d?.additional_info?.type || d.type || d.source;
        // Evidence an automation wrote carries its severity here, because it only
        // emits an insight when the author wrote a highlight to go with it.
        const authoredSeverity = d?.additional_info?.severity;
        const isCritical = d.insight?.some((insight) => insight.severity === 'Critical') || authoredSeverity === 'Critical';
        const isHigh = d.insight?.some((insight) => insight.severity === 'High') || authoredSeverity === 'High';
        const isInfo = d.insight?.some((insight) => insight.severity === 'Info') || authoredSeverity === 'Info';

        // Helper to push card and track severity (for cloud sorting)
        const pushCard = (card) => {
          dynamicCards.push(card);
          if (isCloud) {
            if (isCritical) criticalCards.push(card);
            else if (isHigh) highCards.push(card);
            else if (isInfo) infoCards.push(card);
          }
        };

        if (actionType === AUTHORED_EVIDENCE_RENDERER || actionType === AUTHORED_HTML_EVIDENCE_RENDERER) {
          const card = await authoredCardFor(d, i);
          if (card) pushCard(card);
        }

        // Shared action types
        if (actionType === 'text_enricher') {
          const card = new TextEnricherDynamicCard(d, i);
          if (await card.canRenderContent()) pushCard(card);
        }
        if (actionType === 'nubi_enricher') {
          const card = new LLMResponseCard(d, row);
          if (await card.canRenderContent()) pushCard(card);
        }
        if (actionType == 'prometheus_enricher' || d.type == 'prometheus') {
          const card = new PrometheusCard(d, row);
          if (await card.canRenderContent()) pushCard(card);
        }
        if (actionType == 'webhook_event') {
          const card = new WebhookEventDescription(d, row, i);
          if (await card.canRenderContent()) pushCard(card);
        }

        if (!isK8s && (actionType == 'datadog_logs' || actionType == 'logs')) {
          const card = new SignozDatadogLogCard(d, row, i);
          if (await card.canRenderContent()) dynamicCards.push(card);
        }
        if (actionType == 'datadog_metrics_details' || actionType == 'metrics') {
          const card = new QueryMetricsCard('', d, row, i);
          if (await card.canRenderContent()) dynamicCards.push(card);
        }
        if (actionType == 'datadog_monitors_search') {
          const card = new DatadogMonitorSearch(d, i);
          if (await card.canRenderContent()) dynamicCards.push(card);
        }
        // K8s-only action types
        if (isK8s) {
          if (actionType == 'signoz_logs_enricher' || actionType == 'datadog_logs' || actionType == 'logs' || actionType == 'dynatrace_logs') {
            const card = new SignozDatadogLogCard(d, row, i);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          if (actionType == 'application_performance_metrics') {
            const card = new ExecutePrometheus(d, row, { requireData: true });
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          const hasAnomaly = d?.is_anomaly;
          if (actionType == 'metric_anomaly_enricher' || hasAnomaly) {
            const card = new AnomalyCard(d, row);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          if (actionType == 'argocd_app_history') {
            const card = new ShowingObjectCard(d, row, i);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          if (actionType == 'github_pr_history') {
            const card = new GithubPRHistoryCard(d, row, i);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          if ((actionType == 'diff' || actionType == 'deployment_history') && !repeatedChanges.skip.has(i)) {
            const card = new LastDeploymentCard(d, row, i, repeatedChanges.changes.get(i));
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          if (
            actionType == 'api_traces_enricher' ||
            actionType == 'api_traces_enricher_v2' ||
            actionType == 'datadog_traces' ||
            actionType == 'traces' ||
            actionType == 'chronosphere_traces_enricher'
          ) {
            const card = new TracesCard(d, row, i);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          let serviceMap = false;
          if (d.data) {
            const jsonParsed = safeJSONParse(d.data);
            serviceMap = jsonParsed?.name === 'service_map';
          }
          if (actionType == 'service_map' || serviceMap) {
            const card = new ServiceMapCard(d, row, i);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
          if (actionType === 'knowledge_graph' || actionType === 'knowledge_graph_service_map') {
            const card = new KnowledgeGraphCard(d, row, i);
            if (await card.canRenderContent()) dynamicCards.push(card);
          }
        }

        // Cloud-only action types
        if (isCloud) {
          if (actionType == 'aws_get_resource' || actionType == 'cloud_resource' || actionType == 'cloud_resources') {
            const card = new ResourceCard(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType == 'cloud_logs' || actionType == 'cloud_gcp_audit_log') {
            const card = new CloudLog(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          // 'traces' as well as 'cloud_traces': the GCP enricher writes its span
          // evidence under the plain 'traces' action (Cloud SQL, GKE), and that
          // name was only mapped inside the isK8s branch above. A GCP account
          // resolves to source 'cloud', so every one of those events carried a
          // full trace payload the UI then dropped. Only Cloud Run rendered,
          // because it happens to use the 'cloud_traces' name.
          if (actionType == 'cloud_traces' || actionType == 'traces') {
            const card = new TracesCard(d, row, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType == 'cloud_deployment_diff') {
            // Cloud Run before/after deploy diff — reuses the K8s LastDeploymentCard
            // (renders on evidence.type === 'diff' with data:{old,new} + start_at).
            const card = new LastDeploymentCard(d, row, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType == 'ssh') {
            const card = new CloudSsh(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType == 'cloud_cli') {
            const card = new CloudCli(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          const isCloudWatchAlarm = row?.source == 'AWS_CloudWatch_Alarm';
          if (isCloudWatchAlarm && d?.additional_info?.source == 'Event.Raw') {
            const card = new CloudWatchAlarmEventCard(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType == 'cloud_service_map' || d.type == 'service_map' || d.format == 'service_map') {
            const card = new ServiceMapCard(d, row, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          // The knowledge-graph card was registered only for Kubernetes events, so
          // on a cloud alarm the one piece of evidence holding real traffic
          // dependencies was collected and never drawn. What rendered instead was
          // cloud_service_map, which for AWS carries containment only — a VPC, a
          // security group and the resource itself — making a database alarm look
          // like it had no callers when the same event already carried the
          // "instance CALLS database" edge from VPC flow logs. The card reads
          // nodes/edges straight off the evidence and is provider-agnostic.
          if (actionType === 'knowledge_graph' || actionType === 'knowledge_graph_service_map' || d.type === 'knowledge_graph') {
            const card = new KnowledgeGraphCard(d, row, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType == 'cloud_performance_insights') {
            const card = new PerformanceInsightsCard(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (CF_ACTION_TYPES.includes(d?.additional_info?.action_type)) {
            const card = new CloudFoundryEvidenceCard(d, i);
            if (await card.canRenderContent()) pushCard(card);
          }
          if (actionType === 'proxy_db_query') {
            const wrapped = { ...d, data: { headers: d.headers, rows: d.rows, table_name: d.additional_info?.title || actionType } };
            const card = new ShowingTableCard(wrapped, i);
            if (await card.canRenderContent()) pushCard(card);
          } else if (actionType === 'proxy_ssh_command' || actionType === 'proxy_http_request') {
            const card = new ShowingObjectCard(d, row, i);
            if (await card.canRenderContent()) pushCard(card);
          }
        }

        // A cloud spend anomaly's facts: drawn first, ahead of its tables. The
        // detector stores them last, where chat notifications (which show the
        // first few evidences) leave them out.
        if (isCloud && d?.type === 'spend_anomaly_facts') {
          const card = new SpendAnomalyFactsCard(d, row, i);
          if (await card.canRenderContent()) dynamicCards.unshift(card);
        }

        // Table name handling
        const tableName = d?.data?.table_name || '';
        const tableNames = isK8s ? K8S_TABLE_NAMES : CLOUD_TABLE_NAMES;
        if (tableNames.some((name) => tableName.includes(name))) {
          let card;
          if (isCloud && tableName.includes('Daily Spend Trend')) {
            card = new SpendTrendChartCard(d, i);
          } else if (isCloud && (tableName.includes('Top Contributors') || tableName.includes('Top Resources'))) {
            card = new SpendBreakdownChartCard(d, i);
          } else {
            card = new ShowingTableCard(d, i);
          }
          if (await card.canRenderContent()) pushCard(card);
        }
      }

      // The alert pipeline already ran the rule's query when the alert fired and stored the result,
      // with the object that fired marked. When that stored chart is the one on show, the page's
      // own run of the same query is a repeat of it, so it is left out.
      if (eventGraphCard && showsStoredRuleGraph(dynamicCards, eventGraphCard.queries[0]?.query)) {
        dynamicCards.splice(dynamicCards.indexOf(eventGraphCard), 1);
      }

      // Build final card list
      const availableCards = isK8s ? k8sAvailableCards : cloudAvailableCards;
      let allCards;
      if (isCloud) {
        const sortedAvailableCards = sortAvailableCards(availableCards, criticalCards, highCards, infoCards);
        allCards = [...sortedAvailableCards, ...dynamicCards];
      } else {
        allCards = [...dynamicCards, ...availableCards];
      }

      let canTracesRender = false;
      for (let C of allCards) {
        if (isGenCancelled()) break;
        let card = typeof C === 'function' ? new C() : C;

        if (card.setCleanupCallback) {
          card.setCleanupCallback(removeCardFromMatched);
        }
        if (card.setDataUpdateCallback) {
          card.setDataUpdateCallback(handleCardDataUpdate);
        }
        if (card.id === 'RCACard' && hasWriteAccess(router.query.accountId)) {
          card.onRegenerate = () => handleGenerateRCARef.current(true);
        }
        trackTimeout(() => {
          safeSetState(setCurrentInvestigation, card);
        }, 1);
        try {
          result.canTracesRender = canTracesRender;
          if (await card.canRenderContent(result, row)) {
            if (isGenCancelled()) break;
            // Demo mode only: stage the cards in one at a time so the investigation reads as
            // live work. Everywhere else they land as soon as they can render.
            if (showDemoMessage) {
              await safeDelay(2000);
              if (isGenCancelled()) break;
            }
            safeSetState(setMatchedOptions, (old) => {
              const cardExists = old.some((existingCard) => existingCard.id === card.id);
              if (cardExists) return old;
              // Kubernetes cards go in by the strength of their own finding; cloud cards are
              // ordered before this loop.
              return isK8s ? placeByFinding(old, card) : [...old, card];
            });
            // Dynamic cards are id'd per evidence index ('TracesCard_3'), so the
            // equality check this replaces never matched and CorrespondingEvents — the
            // only reader of canTracesRender — could never render.
            if (isTracesCardId(card.id)) {
              canTracesRender = true;
            }
            // Resume polling if RCA is still in progress (e.g., page refresh during analysis)
            if (card.id === 'RCACard' && card.rcaData?.status?.toUpperCase() === RCA_STATUS.IN_PROGRESS) {
              startRcaPolling();
            }
          } else if (card.id === 'RCACard') {
            safeSetState(setGenerateRcaVisible, true);
          }
        } catch (error) {
          console.error(error);
        } finally {
          safeSetState(setCurrentInvestigation, null);
        }
      }
    }

    if (isRenderInvestigationCard && row?.id) {
      renderEvidenceCardAndRecommendations().catch(console.error);
    }
    return () => {
      cancelGeneration();
    };
  }, [isRenderInvestigationCard, row?.id]);

  useEffect(() => {
    let abortController = null;

    async function loadInsightsData() {
      try {
        let aggregation_key = queryParam.aggregationKey;
        let service_key = queryParam.serviceKey;
        let end_date = queryParam.start_at;
        const response = await apiKubernetes.getEventsSimilarDataAndInsights(
          aggregation_key,
          service_key,
          id,
          end_date,
          row?.cloud_account_id || router.query.accountId,
          abortController?.signal
        );
        // Fast navigation between events re-fires this effect before the previous
        // request resolves; a superseded response must not overwrite state for
        // the event the reader has since moved to.
        if (abortController?.signal?.aborted) return;
        let last7Days = response?.data?.similar_issue_on_same_service_in_7days?.aggregate?.count;
        let last1Days = response?.data?.similar_issue_on_same_service_in_1days?.aggregate?.count;
        const othersData = [];
        // Not this problem repeating — every alert of this rule on this service in
        // the window before it. Labelled in the sidebar as such.
        if (last7Days !== 0) {
          othersData.push(`${last7Days} in the week before`);
        }
        if (last1Days !== 0) {
          othersData.push(`${last1Days} in the day before`);
        }
        setOthersData(othersData);
        const details = podDetailsFromEvidence(row?.evidences);
        if (details) setPodDetails(details);
      } catch (error) {
        if (!abortController?.signal?.aborted) console.error(error);
      }
      if (!abortController?.signal?.aborted && isMountedRef.current) setCurrentInvestigation(null);
    }

    const shouldLoad = Object.keys(queryParam).length > 0 && queryParam.aggregationKey?.trim() != '';
    // Cloud: additional guard - don't load if investigation cards are rendering
    if (shouldLoad && (isK8s || !isRenderInvestigationCard)) {
      abortController = new AbortController();
      setCurrentInvestigation(null);
      setMatchedOptions([]);
      loadInsightsData();
    }
    // Cleanup runs before the effect re-fires on the next dep change (e.g. fast
    // event navigation), so the previous event's in-flight request is aborted
    // before this one starts.
    return () => {
      if (abortController) abortController.abort();
    };
  }, [queryParam?.id, queryParam?.aggregationKey, queryParam?.serviceKey, queryParam?.start_at, source]);

  const handleCardClick = useCallback((cardKey) => {
    readerChoseViewRef.current = true;
    setOpenCardKey((prevOpenCardKey) => {
      const isCurrentlyOpen = prevOpenCardKey === cardKey;
      setCollapsedObj((prevCollapsedObj) => {
        const newCollapsedObj = { ...prevCollapsedObj };
        if (prevOpenCardKey !== null && prevOpenCardKey !== cardKey) {
          newCollapsedObj[prevOpenCardKey] = false;
        }
        newCollapsedObj[cardKey] = !isCurrentlyOpen;
        return newCollapsedObj;
      });
      return isCurrentlyOpen ? null : cardKey;
    });
  }, []);

  // Also fires when the "Take action to fix it" form closes (submit or cancel) —
  // refetch so a just-created InProgress resolution shows a live status without
  // waiting for a poll tick.
  const handleCloseResolveComponent = useCallback(() => {
    setOpenResolveComponentId(null);
    refetchEventResolutions();
  }, [refetchEventResolutions]);

  const handlePodClick = async () => {
    const accountId = row?.cloud_account_id || router.query.accountId;
    let resources = [];
    if (row?.cloud_resource_id || row?.subject_type === SUBJECT_TYPE.POD) {
      resources = await apiKubernetes.getEventSubjectResources({
        resourceId: row?.cloud_resource_id,
        // Only a pod subject needs the by-name lookup; a workload subject is
        // already the resource the event is linked to.
        podName: row?.subject_type === SUBJECT_TYPE.POD ? row?.subject_name : undefined,
        namespace: row?.subject_namespace,
        accountId,
      });
    }
    const href = buildEventSubjectHref(row, resources, router.query.accountId);
    if (href) {
      router.push(href);
    }
  };

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const getTicketDescription = () => {
    let description = '';
    if (isCloud) {
      description = description + '**Where:** ' + row?.subject_namespace + '/' + row?.subject_name + '\n';
    } else {
      description = description + '**Where:** ' + row?.subject_name + '\n';
    }
    if (podDetails?.data?.containers[0]) {
      description = description + '**Image:** ' + podDetails?.data?.containers[0]?.imageName + '\n';
      description = description + '**Container Name:** ' + podDetails?.data?.containers[0]?.name + '\n';
      description =
        description + '**Reason & Exit Code:** ' + podDetails?.data?.containers[0]?.status?.reason ||
        '-' + ' & ' + podDetails?.data?.containers[0]?.status?.exitCode ||
        '-';
    }
    for (let option of matchedOptions) {
      const highlights = option?.getHighLightsData?.() ?? [];
      if (highlights.length > 0) {
        description = description + '\n' + '**' + option.text + ':** ' + highlights.map((f) => f.message).join(', ') + '\n';
      }
    }
    description = description + '\n' + `For more details. Please visit [${getBrandTitle() || DEFAULT_TITLE}](${window.location.href})`;
    return description;
  };

  const updateInvestigateSuccessSnackBar = (severity, message) => {
    if (['success', 'error'].includes(severity)) {
      snackbar[severity](message);
    }
    handleCloseTroubleshootResolution();
  };

  const resetState = () => {
    readerChoseViewRef.current = false;
    setTabValue(1);
    cancelGeneration();
    stopRcaPolling();
    setRow({});
    setIsRenderInvestigationCard(!showDemoMessage);
    setPodDetails({});
    setOthersData([]);
    setLoading(false);
    setMatchedOptions([]);
    setCurrentInvestigation(null);
    setIsGeneratingCards(false);
    setOpenCardKey(null);
    setCollapsedObj({});
    setGenerateRcaVisible(false);
    setEventResolutions([]);
  };

  const getResolutionForCard = (cardId) => {
    const matches = [];
    for (const resolution of eventResolutions) {
      const d = typeof resolution.data === 'string' ? safeJSONParse(resolution.data) : resolution.data;
      const input = d?.data;
      if (input?.card_id === cardId) matches.push(resolution);
    }
    if (matches.length === 0) {
      for (const resolution of eventResolutions) {
        const d = typeof resolution.data === 'string' ? safeJSONParse(resolution.data) : resolution.data;
        const input = d?.data;
        if (input?.card_id) continue;
        // An auto-raised PR records the PR itself — {org, repo, pr_url, provider} — with no nested
        // request under `data`. Requiring one dropped exactly those: the attempt showed up only at
        // the bottom under History, while the action row still offered to raise a second PR for a
        // fix that already had one. The "PR raised" banner already attributes them by provider; this
        // matches it.
        if (cardId === 'MemoryAllocationCard' && input?.container_name) matches.push(resolution);
        else if (cardId?.startsWith('LastDeploymentCard') && input?.revert === true && !input?.container_name) matches.push(resolution);
        else if (cardId === 'AskAiCard' && (d?.provider === 'git' || d?.provider === 'github' || d?.provider === 'gitlab')) matches.push(resolution);
      }
    }
    if (matches.length === 0) return null;
    // Prefer a resolution that's still active or succeeded over one that
    // failed/closed, so a stale failure never hides a working attempt; within
    // each tier prefer one that actually raised a PR (has a link). Rows are
    // ordered updated_at desc, so falling back to the first entry is the
    // newest attempt in that tier. A failed resolution only surfaces when
    // nothing better exists.
    const withLink = (list) => list.find((r) => typeof r?.type_reference_id === 'string' && /^https?:\/\//.test(r.type_reference_id));
    const notFailed = matches.filter((r) => r?.status !== 'Failed');
    return withLink(notFailed) || notFailed[0] || withLink(matches) || matches[0];
  };

  const handleTicketSuccess = () => {
    getTicketData();
  };

  const handleTicketFailure = (res) => {
    snackbar.error(`Failed! ${res}.`);
  };

  const handleCloseTroubleshootResolution = () => {
    setIsTroubleshootFormOpen(false);
  };

  // Memoized: avoids re-running 3 regexes on every render (was called 5× inline with same args)
  const handleGenerateRCA = (regenerate = false) => {
    apiKubernetes
      .generateRCA(id, router.query.accountId, true, regenerate)
      .then((response) => {
        if (response?.status) {
          const responseStatus = response.status.toUpperCase();
          const rcaCard = new RCACard();
          rcaCard.event = row;
          rcaCard.renderContent = true;
          if (hasWriteAccess(router.query.accountId)) {
            rcaCard.onRegenerate = () => handleGenerateRCARef.current(true);
          }

          if (responseStatus === RCA_STATUS.COMPLETED) {
            // Already completed (re-trigger of existing RCA) — show results directly
            rcaCard.rcaData = {
              ...response,
              file_details: {},
              status: response.status,
              summary: response.summary,
              analysis: response.analysis,
              outdated: response.outdated,
              format_source: response.format_source,
              generated_at: response.generated_at,
            };
            rcaCard.insightData = [{ message: 'Postmortem is ready', severity: 'Info' }];
          } else if (responseStatus === RCA_STATUS.FAILED) {
            rcaCard.rcaData = {
              ...response,
              status: response.status,
              status_reason: response.status_reason,
              analysis: response.analysis,
              generated_at: response.generated_at,
            };
            rcaCard.insightData = [
              { message: response.status_reason || 'Postmortem hit a snag — try re-triggering or check back later', severity: 'Error' },
            ];
          } else {
            // IN_PROGRESS — start polling
            rcaCard.rcaData = { ...response, status: RCA_STATUS.IN_PROGRESS };
            rcaCard.insightData = [{ message: 'Postmortem is underway — check back shortly for results', severity: 'Info' }];
            startRcaPolling();
          }

          if (handleCardDataUpdate) {
            rcaCard.setDataUpdateCallback(handleCardDataUpdate);
          }
          setMatchedOptions((prev) => {
            const existingIndex = prev.findIndex((option) => option.id === 'RCACard');
            if (existingIndex !== -1) {
              const next = [...prev];
              next[existingIndex] = rcaCard;
              return next;
            }
            return [...prev, rcaCard];
          });
          setGenerateRcaVisible(false);
          setTabValue(2); // Switch to RCA tab
        }
      })
      .catch((err) => {
        console.error('Failed to generate postmortem', { id, accountId: router.query.accountId, err });
        snackbar.error('Failed to generate the postmortem. Try again.');
      });
  };
  handleGenerateRCARef.current = handleGenerateRCA;

  const aiCreateFeedback = async (createFeedbackObject) => {
    if (row.id) {
      await apiAskNudgebee.createAiFeedback({
        session_id: row.id,
        module: 'investigate',
        question: '',
        llm_response: '',
        user_corrected_response: '',
        additional_notes: createFeedbackObject.type == 'thumbs_up' ? 'User liked the Response' : createFeedbackObject.message,
        conversation_id: row.id,
        cloud_account_id: router.query.accountId || row.cloud_account_id,
        useful: createFeedbackObject.type == 'thumbs_up',
      });
    }
  };

  // AskAiCard's code fix used to be excluded here, back when this fed a "Take action to fix it" bar
  // in the analysis footer and a second button beside its own diff would have competed with it. That
  // bar is now a signpost to this tab, so excluding it only hid the most direct fix from the one
  // place that claims to list them all — and undercounted the badge with it. It still renders under
  // its diff too; both open the same modal.
  const remediationRows = useMemo(
    () => matchedOptions.filter((option) => cardOffersAction(option) && hasWriteAccess(router.query.accountId)),
    [matchedOptions, router.query.accountId]
  );

  // The assistant's saved plan, held here so the tab can count its actions before the tab is opened.
  // The page is its one owner: it reads the saved plan when the analysis completes or is refreshed
  // (a read never generates one), and the panel reports a plan it generates through onPlanChange.
  const askAiCard = useMemo(() => matchedOptions.find((option) => option?.id === 'AskAiCard'), [matchedOptions]);
  const remediationEventId = row?.id || router.query.id;
  const remediationAccountId = row?.cloud_account_id || router.query.accountId;
  // Names the analysis the plan belongs to; '' until that analysis is complete, which is also when
  // the panel is shown. A refresh bumps refreshRenderId, so a plan read for the old analysis is dropped.
  const remediationPlanKey =
    askAiCard && !askAiCard.errorMessage && askAiCard.isCompleted?.() && remediationEventId && remediationAccountId
      ? `${remediationEventId}-${askAiCard.refreshRenderId || 0}`
      : '';
  // Similar past incidents (#42424). The page owns the search, so its tab and the Remediation tab's "Fixed before" read
  // one result, and its poll survives switching tabs. The plan key names the completed analysis: a re-run reads again,
  // and the search can only start once there is one.
  const similarIncidents = useSimilarIncidents(remediationAccountId, remediationEventId, remediationPlanKey);
  const hasSimilarTab = hasAskAiTab && similarIncidents.view.kind !== 'hidden';
  const similarCount = similarMatchCount(similarIncidents.view);
  const pastFixes = pastFixesOf(similarIncidents.view);
  // Tab 0 only exists while the AskAiCard does, and tab 4 while the account has similar incidents on. If either goes
  // away while selected, show Evidence rather than pointing Tabs at a value it has no child for.
  const activeTab = (tabValue === 0 && !hasAskAiTab) || (tabValue === 4 && !hasSimilarTab) ? 1 : tabValue;
  // One owner for the remediation reads (useRemediationRead): reads never overlap, a slow read is never thrown away,
  // and a reload asked during a read runs once it settles. The key names the analysis the plan belongs to; before the
  // analysis completes the event is still read once, so the remediation loop's state shows (a duplicate has no
  // analysis of its own). With the loop off nothing polls: one read per key, as before.
  // The tenant's remediation loop flag (EVENT_REMEDIATION_LOOP, the tenant-wide row the servers read too): null while it
  // is read. Which panel the tab shows follows it, never the read: with it off the old panel shows whatever the read
  // answers (an error, null on a demo account), and the event is read once per analysis, as before the loop.
  const loopFlag = useFeatureAccess('EVENT_REMEDIATION_LOOP');
  const remediationReadKey = remediationReadKeyFor({
    accountId: remediationAccountId,
    eventId: remediationEventId,
    planKey: remediationPlanKey,
    loopFlag,
  });
  // The alert's conversations (its own, and its main event's on a duplicate): a follow-up the chat shows in one of
  // them reads at once, so an approval asked in chat appears here within one read.
  const [loopPrimaryFingerprint, setLoopPrimaryFingerprint] = useState('');
  const remediationRead = useRemediationRead({
    accountId: remediationAccountId,
    eventId: remediationEventId,
    readKey: remediationReadKey,
    // Only with the loop flag on: a flag-off page reads the remediation once per analysis, as before the loop.
    sessionIds: loopFlag === true ? [row?.fingerprint, loopPrimaryFingerprint].filter(Boolean).map((fp) => `event-${fp}`) : [],
    onFollowup: () => startResolutionsPoll(),
  });
  const remediationPlanReady = !!remediationPlanKey && remediationRead.key === remediationPlanKey;
  const remediationPlan = remediationPlanReady && isRemediationPlan(remediationRead.res) ? remediationRead.res : null;
  // The whole remediation read, and its `loop` object: present only while the tenant's remediation loop is on. The
  // loop state of this event's last read stays on screen while a newer key is read.
  const remediationReadRes = remediationRead.eventId === String(remediationEventId || '') ? remediationRead.res : null;
  // Loop on is sticky per event (useStickyLoop): once a read had a loop, the old panel never comes back for this event,
  // whatever a later read returns; the old panel shows only after a read affirmatively came back without one.
  const stickyLoop = useStickyLoop({
    eventId: remediationEventId,
    res: remediationReadRes,
    planKey: remediationPlanKey,
    readKey: remediationRead.key,
  });
  const { loopOn: remediationLoopOn, legacy: showLegacyRemediation } = remediationPanelsFor({ loopFlag, sticky: stickyLoop });
  const remediationRes = remediationLoopOn ? stickyLoop.loopRes : remediationReadRes;
  const remediationLoop = loopOf(remediationRes);
  // The investigation's progress, as the analysis card shows it: the Remediation tab's empty state follows it (the fix
  // options are made from the investigation once it completes). The card reads its status only while it is on screen,
  // so while the Remediation tab is, the page reads it through the card every 10 s until it ends.
  const [, setInvestigationReads] = useState(0);
  const investigationState = !askAiCard
    ? ''
    : askAiCard.isCompleted?.()
    ? 'complete'
    : askAiCard.isFailed?.() || askAiCard.isError?.()
    ? 'failed'
    : 'running';
  const investigationProgress = {
    state: investigationState,
    stage: investigationState === 'running' ? describeAnalysisStage(askAiCard?.aiData?.task_statuses) : '',
  };
  const readInvestigationHere = remediationLoopOn && activeTab === 3 && investigationState === 'running' && !!askAiCard?.readStatusOnce;
  useEffect(() => {
    if (!readInvestigationHere) return undefined;
    let cancelled = false;
    let timer = null;
    const read = async () => {
      try {
        await askAiCard.readStatusOnce();
      } catch {
        // The next read tries again.
      }
      if (cancelled) return;
      setInvestigationReads((n) => n + 1);
      timer = setTimeout(read, 10000);
    };
    timer = setTimeout(read, 10000);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [readInvestigationHere, askAiCard]);
  // The investigation card says where its next steps became runnable: "N fixes ready" or "preparing", and opens the
  // Remediation tab. Only with the loop on and for this event's own plan.
  const remediationLinkCount = remediationLoopOn ? planOptions(remediationRes).length : 0;
  const remediationLinkPreparing = remediationLoopOn && remediationLoop?.plan_status === 'preparing';
  useEffect(() => {
    if (!askAiCard) return;
    const link =
      remediationLinkCount > 0 || remediationLinkPreparing
        ? { count: remediationLinkCount, preparing: remediationLinkPreparing && remediationLinkCount === 0, open: () => setTabValue(3) }
        : null;
    askAiCard.remediationLink = link;
    askAiCard.remediationLoopOn = remediationLoopOn;
    window.dispatchEvent(new CustomEvent('nb:remediation-link', { detail: { eventId: askAiCard.event?.id, link, loopOn: remediationLoopOn } }));
  }, [askAiCard, remediationLinkCount, remediationLinkPreparing, remediationLoopOn]);
  useEffect(() => {
    setLoopPrimaryFingerprint(remediationLoop?.primary_fingerprint || '');
  }, [remediationLoop?.primary_fingerprint]);
  // A duplicate's plan, runs and approvals are its main event's: the loop reads the main event's run rows too, each
  // time the remediation is read.
  const loopPrimaryId =
    remediationLoop?.primary_event_id && String(remediationLoop.primary_event_id) !== String(remediationEventId || '')
      ? String(remediationLoop.primary_event_id)
      : '';
  const [loopPrimaryRows, setLoopPrimaryRows] = useState({ id: '', rows: [] });
  useEffect(() => {
    if (!loopPrimaryId) return undefined;
    let cancelled = false;
    apiRecommendations
      .listEventResolutions(loopPrimaryId)
      .then((rows) => {
        if (!cancelled) setLoopPrimaryRows({ id: loopPrimaryId, rows: Array.isArray(rows) ? rows : [] });
      })
      .catch((err) => console.error('Failed to load the main event resolutions', err));
    return () => {
      cancelled = true;
    };
  }, [loopPrimaryId, remediationRead.readCount]);
  const loopResolutions = loopPrimaryId ? (loopPrimaryRows.id === loopPrimaryId ? loopPrimaryRows.rows : []) : eventResolutions;
  // Polling while something moves without the person (the read says so), or while the panel waits on a pick or an
  // approved change it sent.
  const [loopPanelWaiting, setLoopPanelWaiting] = useState(false);
  const remediationLoopPolls =
    remediationLoopOn &&
    (loopPanelWaiting || loopNeedsPoll({ loop: remediationLoop, res: remediationRes, rows: loopResolutions, nbStatus: row?.nb_status }));
  const { setPolling: setRemediationPolling, reload: reloadRemediation } = remediationRead;
  // While the panel waits on a change it approved, each remediation read also re-reads the event's run records: the
  // new run row is what ends "Fixing · Running the change", whatever the conversation is busy with.
  const remediationReadCount = remediationRead.readCount;
  useEffect(() => {
    if (loopPanelWaiting && remediationReadCount) refetchEventResolutions();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [remediationReadCount]);
  // The read says when the event was resolved (relevance.alert_state): the left panel's status follows it at once,
  // without waiting for the event to be re-loaded. Only for the event's own plan, not a duplicate's main event.
  const loopResolved = remediationLoop?.relevance?.alert_state === 'resolved' && !loopPrimaryId;
  useEffect(() => {
    if (loopResolved && row?.id && String(row?.nb_status || '').toUpperCase() !== 'RESOLVED') {
      setRow((prev) => (prev?.id === row.id ? { ...prev, nb_status: 'RESOLVED' } : prev));
    }
  }, [loopResolved, row?.id, row?.nb_status]);
  useEffect(() => {
    setRemediationPolling(remediationLoopPolls);
  }, [remediationLoopPolls, setRemediationPolling]);
  const reloadRemediationLoop = () => {
    reloadRemediation();
    startResolutionsPoll();
  };
  // Shown in the left panel: an option is under way and the event is not resolved yet.
  const remediationLoopChosen = remediationLoopOn ? chosenOption(remediationRes, loopResolutions, row?.nb_status) : null;
  const remediationLoopFixing = !!remediationLoopChosen && !remediationLoopChosen.done;
  // A person resolved the event from the tab ("Likely fixed · Resolve"), or the read says it is resolved: while the row
  // here still reads open, each remediation read also re-reads the event's status and labels (nb_resolved_by), so
  // "Fixed by …", Status and State follow without a reload. Nothing resolves the event by itself.
  const [loopResolveConfirmed, setLoopResolveConfirmed] = useState(0);
  const loopAwaitsResolve =
    remediationLoopOn && String(row?.nb_status || '').toUpperCase() !== 'RESOLVED' && (loopResolveConfirmed > 0 || (loopResolved && !loopPrimaryId));
  const eventStatusReadRef = useRef(false);
  useEffect(() => {
    if (!loopAwaitsResolve || !row?.id || eventStatusReadRef.current) return;
    eventStatusReadRef.current = true;
    const eventId = row.id;
    apiKubernetes
      .resolveEventRecord(eventId, router.query.accountId)
      .then((res) => {
        const fresh = res?.data?.events?.[0];
        if (!fresh || !isMountedRef.current) return;
        setRow((prev) =>
          prev?.id === eventId
            ? { ...prev, nb_status: fresh.nb_status, status: fresh.status, ends_at: fresh.ends_at, labels: fresh.labels ?? prev.labels }
            : prev
        );
      })
      .catch(() => {})
      .finally(() => {
        eventStatusReadRef.current = false;
      });
    // Once per remediation read while the resolve is awaited.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loopAwaitsResolve, remediationReadCount, loopResolveConfirmed, row?.id]);
  const handleRemediationPlanChange = (plan) => {
    // A plan that finishes generating after the analysis was refreshed belongs to the old analysis.
    remediationRead.setPlan(plan, remediationPlanKey);
  };

  // How many things this user can run from the tab right now: the built-in rows (already limited to
  // write access) plus the plan's actions that carry something to run. Drives the tab badge and the
  // signpost at the end of the analysis, so both agree without recomputing the filter.
  // With the remediation loop on, the tab runs nothing itself: what needs the person is the approvals waiting there.
  const remediationActionCount = remediationLoopOn
    ? pendingFor(remediationLoop).web.length
    : remediationRows.length + (hasWriteAccess(router.query.accountId) ? runnableActionCount(remediationPlan) : 0);
  // "No fixes are available" is only true once the assistant has nothing to add either: it has no
  // analysis to plan from, or its plan is known and proposes no action. While a plan is still being
  // read or generated the line stays off, so it never sits above fixes that are about to appear.
  const assistantHasNothingToAdd = !askAiCard || !!askAiCard.errorMessage || (!!remediationPlan && remediationPlan.actions.length === 0);

  // Undo dispatches through the same apply endpoint as everything else, so it is recorded, audited
  // and polled exactly like the action it reverses — an undo is an action, not a special case.
  const [undoingCardId, setUndoingCardId] = useState(null);
  const [pendingUndo, setPendingUndo] = useState(null);
  // Mirrors the account currently on screen, so an undo that resolves after a shallow re-route can
  // tell whether its result still belongs to what the operator is looking at.
  const undoAccountRef = useRef(row?.cloud_account_id || router.query.accountId);
  useEffect(() => {
    undoAccountRef.current = row?.cloud_account_id || router.query.accountId;
  }, [row?.cloud_account_id, router.query.accountId]);
  const handleUndo = useCallback(
    async (cardId, payload) => {
      // The page re-routes shallowly (see the router.push with { shallow: true } above), so the
      // account can change underneath an in-flight undo without this component ever unmounting.
      // Capture the account the request was sent for and drop the result if it has moved on, rather
      // than reporting one account's outcome while another is on screen.
      const requestAccountId = row?.cloud_account_id || router.query.accountId;
      setUndoingCardId(cardId);
      try {
        const res = await apiRecommendations.applyRecommendation(requestAccountId, row?.id, payload, 'kubernetes', {}, 'event');
        if (undoAccountRef.current !== requestAccountId) return;
        if (res?.errors) {
          snackbar.error(`Undo failed: ${parseHttpResponseBodyMessage(res) || 'the request was rejected'}`);
        } else {
          snackbar.success('Undo started');
          // The new attempt is InProgress, so this restarts the poll that renders its outcome.
          refetchEventResolutions();
        }
      } catch (err) {
        if (undoAccountRef.current !== requestAccountId) return;
        snackbar.error(`Undo failed: ${err?.message || 'the request could not be sent'}`);
      } finally {
        setUndoingCardId(null);
      }
    },
    [row?.cloud_account_id, row?.id, router.query.accountId, refetchEventResolutions]
  );

  // Every resolution on this event, newest first — the fixes still offered above show only their
  // latest attempt, and an action that is no longer offered (or was started by Nubi or an
  // automation) would otherwise leave no trace on the page at all.
  // Repeated attempts at the same thing collapse into one row with a count. Four identical
  // failures printed in full is four copies of one fact, and it buries anything that differs.
  // Section headers orient the reader; they should not compete with the rows for weight.
  const remediationSectionSx = {
    fontSize: ds.text.small,
    fontWeight: ds.weight.semibold,
    letterSpacing: '0.08em',
    textTransform: 'uppercase',
    color: ds.gray[600],
  };

  // How many times each card's action has been attempted on this event. Repeating a failing action
  // is the pattern worth interrupting, and the count is already implicit in the resolutions we hold.
  const attemptsByCard = useMemo(() => {
    const counts = {};
    for (const run of Array.isArray(eventResolutions) ? eventResolutions : []) {
      const data = typeof run?.data === 'string' ? safeJSONParse(run.data) : run?.data;
      const cardId = data?.data?.card_id;
      if (cardId) counts[cardId] = (counts[cardId] || 0) + 1;
    }
    return counts;
  }, [eventResolutions]);

  const previousRuns = useMemo(() => {
    // Every attempt, including the one an action row is currently showing the state of. Excluding
    // those kept one attempt from reading as two, but it also meant the chronology was missing
    // whatever had most recently happened — an event whose only action was a raised PR showed
    // "History (1)" listing something else entirely, and no sign of the PR. The row answers "where
    // does this action stand"; this list answers "what has been done to this event, and when".
    const rows = Array.isArray(eventResolutions) ? eventResolutions : [];
    const grouped = [];
    for (const run of rows) {
      // Prefer the label of the card that offered the action. Without this the same fix reads as
      // "Check if Resource allocation is sufficient" in the action list and "Memory Allocation" in
      // the history, which makes one action look like two.
      const label = remediationRunLabel(run, matchedOptions);
      const last = grouped[grouped.length - 1];
      // Only consecutive runs collapse, so the list still reads as a chronology.
      if (last && last.label === label && last.run.status === run.status && last.run.status_message === run.status_message) {
        last.count += 1;
        last.oldest = run;
        continue;
      }
      grouped.push({ key: run.id, label, run, count: 1, oldest: run });
    }
    return grouped;
    // matchedOptions supplies each run's label, so a late-arriving card must re-label the history.
  }, [eventResolutions, matchedOptions]);

  const aiAnalysisFeedback = () => {
    return (
      <>
        {row?.id && askAiCard && (
          <Box sx={{ display: 'flex', gap: 'var(--ds-space-6)', justifyContent: 'space-between' }}>
            {askAiCard?.isCompleted() && (
              <Box
                sx={{
                  display: 'flex',
                  alignItems: 'flex-start',
                  gap: 'var(--ds-space-1)',
                  flexDirection: 'column',
                  mb: 'var(--ds-space-5)',
                  mt: 'var(--ds-space-3)',
                }}
              >
                <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', color: ds.gray[700] }}>Was this helpful?</Typography>
                <FeedbackVote onFeedbackSubmit={(feedbackObject) => aiCreateFeedback(feedbackObject)} sentFeedback={sentFeedback} />
              </Box>
            )}
          </Box>
        )}
      </>
    );
  };

  // K8s: Trend chart
  useEffect(() => {
    if (!showTrendChart) return;
    let cancelled = false;
    setIsTrendChartLoading(true);

    const query = {
      subject_namespace: row?.subject_namespace,
      subject_type: row?.subject_type,
      aggregation_key: row?.aggregation_key,
      start_date: new Date(new Date().getTime() - 24 * 60 * 60 * 1000),
      end_date: new Date(),
      subject_name: row?.subject_name,
    };

    apiKubernetes
      .getK8sEventGroupings(1000, 0, query)
      .then((res) => {
        if (cancelled || !isMountedRef.current) return;
        let data = [];
        let labels = [];
        res.data.event_groupings.forEach((item) => {
          data.push(item.event_count);
          labels.push(getDateString(item.created_at));
        });
        setTrendChartData({ data, labels });
      })
      .catch((err) => {
        if (!cancelled) console.error('Failed to load event trend chart data', err);
      })
      .finally(() => {
        if (!cancelled && isMountedRef.current) setIsTrendChartLoading(false);
      });

    return () => {
      cancelled = true;
    };
  }, [showTrendChart]);

  const referenceLinks = useMemo(() => {
    const evidences = row?.evidences || [];
    return evidences
      ?.map((e, i) => ({
        title: e?.additional_info?.title || e?.additional_info?.action_name || `Reference ${i}`,
        url: e?.additional_info?.reference_url,
      }))
      .filter((f) => f.url);
  }, [row?.evidences]);

  const showReferenceLinks = () => {
    if (referenceLinks.length) {
      return (
        <Box sx={{ mt: ds.space[4] }}>
          <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', fontWeight: 'var(--ds-font-weight-medium)', mb: ds.space[2] }}>References</Typography>
          <Divider sx={{ mb: ds.space[3] }} />
          <Box
            component='ul'
            sx={{ listStyleType: 'disc', pl: 'var(--ds-space-4)', m: 0, display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}
          >
            {referenceLinks.map((d) => (
              <li key={d.url}>
                <Link href={d.url} openInNew style={{ fontSize: 'var(--ds-text-body-lg)', color: ds.blue[600] }}>
                  {d.title}
                </Link>
              </li>
            ))}
          </Box>
        </Box>
      );
    }
  };

  // Determine details path prefix based on source

  return (
    <>
      {isTicketCreateFormOpen ? (
        <TicketCreatePopupForm
          open={isTicketCreateFormOpen}
          handleClose={closeTicketCreateForm}
          onClose={closeTicketCreateForm}
          onSuccess={handleTicketSuccess}
          onFailure={handleTicketFailure}
          ticketData={{
            subject: `Investigate Issue - ${row.title}`,
            description: getTicketDescription(),
            accountId: router.query.accountId,
          }}
          ticketUrl={{}}
          reference={{
            id: row?.fingerprint,
            type: 'kubernetes',
          }}
        />
      ) : null}
      <Modal
        width='lg'
        open={isTroubleshootFormOpen}
        handleClose={handleCloseTroubleshootResolution}
        title={`Resolve Event at ${row?.subject_name}`}
        loader={loading}
        sx={{
          '& .MuiPaper-root': {
            maxWidth: ds.space.mul(1, 195),
            '& .MuiDialogContent-root': {
              padding: 'var(--ds-space-4) var(--ds-space-6) 0 var(--ds-space-6)',
            },
          },
        }}
      >
        <InvestigateResolution
          accountId={router.query.accountId}
          row={row}
          handleClose={handleCloseTroubleshootResolution}
          updateInvestigateSuccessSnackBar={updateInvestigateSuccessSnackBar}
        />
      </Modal>
      {/* K8s-only modals */}
      {isK8s && isUpdateEvent && (
        <UpdateEvent
          selectedEvent={row}
          handlePopupClose={() => setIsUpdateEvent(false)}
          onUpdated={() => loadData(row.id)}
          isUpdateEvent={isUpdateEvent}
        />
      )}
      {isClassifyModalOpen && (
        <EventClassifyModal
          open={isClassifyModalOpen}
          handleClose={() => setIsClassifyModalOpen(false)}
          event={{
            id: row?.id,
            title: row?.title,
            fingerprint: row?.fingerprint,
            accountId: router.query.accountId || row?.cloud_account_id,
          }}
          onSuccess={(update) => {
            setRow((prev) => ({
              ...prev,
              ...(update.newStatus != null ? { nb_status: update.newStatus } : {}),
              ...(update.newPriority != null ? { computed_priority: update.newPriority } : {}),
              ...(update.snoozedUntil != null ? { snoozed_until: update.snoozedUntil } : {}),
            }));
          }}
        />
      )}
      {showTemplatesModal && (
        <WorkflowTemplatesModal
          open={showTemplatesModal}
          onClose={() => setShowTemplatesModal(false)}
          accountId={router.query.accountId}
          eventSources={row?.source ? [row.source] : undefined}
          alertNames={templateAlertName ? [templateAlertName] : undefined}
          subjectTypes={row?.subject_type ? [row.subject_type] : undefined}
          eventContext={eventContextForTemplate}
          onCreateWithAI={() => {
            setShowTemplatesModal(false);
            setShowAiGenerateModal(true);
          }}
        />
      )}
      {showAiGenerateModal && (
        <AiGenerateWorkflowModal
          open={showAiGenerateModal}
          onClose={() => {
            if (!aiGenerateLoading) {
              setShowAiGenerateModal(false);
            }
          }}
          onGenerate={handleAiGenerateWorkflow}
          onGenerateAsync={handleGenerateWorkflowAsync}
          onPollConversation={handlePollWorkflowConversation}
          onApproveOrRespond={handleApproveOrRespondWorkflow}
          onWorkflowCompleted={handleWorkflowCompleted}
          onRunNow={hasWriteAccess(row?.cloud_account_id || router.query.accountId) ? handleRunBuiltWorkflow : undefined}
          loading={aiGenerateLoading}
        />
      )}
      {isK8s && (
        <Modal width='md' open={openKB} handleClose={handleCloseKB} title={'Knowledge Base'} loader={loading} maxHeight='92vh'>
          <KnowledgeBase troubleShootingEvent={row} preLoadedKnowledgeBase={knowledgeBase} />
        </Modal>
      )}
      <Modal width='md' open={showTrendChart} handleClose={() => setShowTrendChart(false)} title={'Event Trend Chart'} loader={loading}>
        <Box sx={{ mb: ds.space[5] }}>
          <Chart.Line data={trendChartData.data} labels={trendChartData.labels} loading={isTrendChartLoading} integerYlabel={true} />
        </Box>
      </Modal>
      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: sidebarCollapsed
            ? 'auto 1fr'
            : {
                xs: `${ds.space.mul(1, 70)} 1fr`,
                '@media (min-width: 1350px)': {
                  gridTemplateColumns: `${ds.space.mul(1, 80)} 1fr`,
                },
              },
          gap: 'var(--ds-space-2)',
          pt: 'var(--ds-space-4)',
          alignItems: 'flex-start',
          position: 'relative',
          top: 0,
        }}
      >
        {/* SIDEBAR */}
        {loading ? (
          <Skeleton shape='rect' height={`calc(100vh - ${ds.space.mul(1, 30)})`} width='95%' />
        ) : (
          <InvestigateSidebar
            row={row}
            remediationLoopOn={remediationLoopOn}
            podDetails={podDetails}
            othersData={othersData}
            alertLabels={alertLabels}
            alertRules={alertRules}
            queryParam={queryParam}
            isK8s={isK8s}
            isCloud={isCloud}
            sourceKnown={sourceKnown}
            onPodClick={handlePodClick}
            onRowChange={setRow}
            remediationFixing={remediationLoopFixing}
            onCreateTicket={(r) => {
              setTicketData(r);
              setIsTicketCreateFormOpen(true);
            }}
            onResetState={resetState}
            collapsed={sidebarCollapsed}
            onToggleCollapse={() => setSidebarCollapsed((prev) => !prev)}
          />
        )}

        {/* MAIN CONTENT */}
        {loading ? (
          <Skeleton shape='rect' height={`calc(100vh - ${ds.space.mul(1, 30)})`} width='100%' />
        ) : (
          <>
            <Box
              sx={{
                minWidth: 0,
                width: '100%',
                maxWidth: '100%',
                overflow: 'hidden',
                backgroundColor: ds.background[100],
                border: `0.5px solid ${ds.gray[300]}`,
                borderRadius: 'var(--ds-radius-lg)',
              }}
            >
              <Box
                sx={{
                  height: `calc(100vh - ${ds.space.mul(0, 55)})`,
                  p: '0 var(--ds-space-2) var(--ds-space-3) var(--ds-space-2)',
                  display: 'flex',
                  flexDirection: 'column',
                  position: 'relative',
                  overflow: 'auto',
                  '::-webkit-scrollbar': { width: ds.space.mul(0, 3) },
                  '::-webkit-scrollbar-track': { background: ds.gray[100], borderRadius: 'var(--ds-radius-lg)' },
                  '::-webkit-scrollbar-thumb': { background: ds.gray[400], borderRadius: 'var(--ds-radius-lg)' },
                  '::-webkit-scrollbar-thumb:hover': { background: ds.gray[400] },
                }}
              >
                {isRenderInvestigationCard ? (
                  <>
                    {/* Sticky header section */}
                    <Box
                      sx={{
                        position: 'sticky',
                        top: 0,
                        minHeight: ds.space.mul(1, 10),
                        zIndex: 8,
                        backgroundColor: ds.background[100],
                        pt: 'var(--ds-space-2)',
                        pb: 'var(--ds-space-2)',
                      }}
                    >
                      <Box
                        sx={{
                          display: 'flex',
                          gap: 'var(--ds-space-2)',
                          width: '100%',
                          alignItems: 'center',
                          borderBottom: 1,
                          borderColor: 'divider',
                        }}
                      >
                        {isGeneratingCards ? (
                          <Box mt={ds.space[0]} sx={{ display: 'flex', alignItems: 'center' }}>
                            <CircularProgress size={20} sx={{ color: ds.yellow[500], width: ds.space[5], height: ds.space[5] }} />
                          </Box>
                        ) : (
                          !matchedOptions.some((option) => option?.id === 'AskAiCard') && (
                            <Box mt={ds.space[0]} sx={{ display: 'flex', alignItems: 'center' }}>
                              <SafeIcon src={getNubiIconUrl()} alt={assistantName} width={24} height={24} />
                            </Box>
                          )
                        )}
                        <Box
                          // A click on a tab is the reader choosing a view, including a click on the tab
                          // already selected, which Tabs does not report as a change. A disabled tab is not
                          // a choice.
                          onClickCapture={(event) => {
                            const tab = event.target.closest?.('[role="tab"]');
                            if (tab && !tab.disabled && tab.getAttribute('aria-disabled') !== 'true') readerChoseViewRef.current = true;
                          }}
                          sx={{
                            textTransform: 'capitalize',
                            flex: 1,
                            '.MuiTabs-root': { minHeight: `${ds.space.mul(0, 21)} !important` },
                            '.MuiTab-root': {
                              color: ds.gray[700],
                              textTransform: 'none',
                              fontSize: 'var(--ds-text-small)',
                              padding: 'var(--ds-space-2) !important',
                              minHeight: 0,
                              borderRadius: 'var(--ds-radius-sm)',
                            },
                            '.MuiTabs-indicator': { bgcolor: ds.blue[500], borderRadius: 'var(--ds-radius-sm)' },
                            '.MuiTab-root.Mui-selected': { color: ds.gray[700], bgcolor: ds.blue[100] },
                          }}
                        >
                          <Tabs value={activeTab} onChange={handleTabChange} aria-label='basic tabs example'>
                            {/* Present from the start, disabled until the analysis card exists, so the tab bar
                                does not gain a tab partway through loading. */}
                            {(hasAskAiTab || (isGeneratingCards && isRenderInvestigationCard)) && (
                              <Tab
                                label={
                                  <Box component='span' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
                                    <SafeIcon src={getNubiIconUrl()} alt={assistantName} width={18} height={18} />
                                    Investigation Analysis
                                  </Box>
                                }
                                {...a11yProps(0)}
                                disabled={!!currentInvestigation || isGeneratingCards || !hasAskAiTab}
                                value={0}
                              />
                            )}
                            <Tab
                              label={
                                <Box component='span' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
                                  {/* Renamed from "Tasks": this panel renders the investigation's evidence
                                      cards. Nothing in it is a task, and the honest name frees "Remediation"
                                      for the tab that actually acts on the event. */}
                                  Evidence
                                  {/* Hidden until the cards are built: a partial count climbs from 0. */}
                                  {!isGeneratingCards && row?.id && (
                                    <Box
                                      component='span'
                                      sx={{ fontWeight: 'var(--ds-font-weight-regular)', color: ds.gray[600], fontSize: 'var(--ds-text-small)' }}
                                    >
                                      ({matchedOptions.filter((option) => option?.id !== 'AskAiCard' && option?.id !== 'RCACard').length})
                                    </Box>
                                  )}
                                </Box>
                              }
                              {...a11yProps(1)}
                              value={1}
                            />
                            {!isGeneratingCards && matchedOptions.some((option) => option?.id === 'RCACard') && (
                              <Tab label='Postmortem' {...a11yProps(2)} value={2} />
                            )}
                            {/* One home for acting on the event. Every way of fixing it lives here —
                                known fixes, the generated plan, automations — instead of being spread
                                across the analysis footer, a mid-page panel and the toolbar. */}
                            <Tab
                              label={
                                <Box component='span' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
                                  Remediation
                                  {remediationActionCount > 0 && (
                                    <Box component='span' sx={{ fontWeight: ds.weight.regular, color: ds.gray[600], fontSize: ds.text.small }}>
                                      ({remediationActionCount})
                                    </Box>
                                  )}
                                </Box>
                              }
                              {...a11yProps(3)}
                              value={3}
                            />
                            {/* Last, so appearing once the flag is read moves no other tab. */}
                            {hasSimilarTab && (
                              <Tab
                                data-testid='similar-incidents-tab'
                                label={
                                  <Box component='span' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
                                    Similar incidents
                                    {similarCount !== null && (
                                      <Box component='span' sx={{ fontWeight: ds.weight.regular, color: ds.gray[600], fontSize: ds.text.small }}>
                                        ({similarCount})
                                      </Box>
                                    )}
                                  </Box>
                                }
                                {...a11yProps(4)}
                                value={4}
                              />
                            )}
                          </Tabs>
                        </Box>
                        <Box sx={{ display: 'flex', alignItems: 'center', pb: 'var(--ds-space-2)' }}>
                          {/* ── Status chips (informational state, shown first) ── */}
                          {/* Grouped + spaced apart, and separated from the action buttons via mr. */}
                          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)', mr: 'var(--ds-space-4)' }}>
                            {/* Workflow Resolution Status */}
                            {(() => {
                              const res = eventResolutions.find((r) => r.type === 'WorkflowExecution');
                              if (!res) return null;
                              const tone = res.status === 'Success' ? 'success' : res.status === 'InProgress' ? 'warning' : 'critical';
                              const statusLabel =
                                res.status === 'Success'
                                  ? 'Resolved via Workflow'
                                  : res.status === 'InProgress'
                                  ? 'Workflow Running...'
                                  : 'Workflow Failed';
                              return (
                                <Box
                                  component='button'
                                  type='button'
                                  data-testid='workflow-resolution-btn'
                                  sx={{
                                    display: 'inline-flex',
                                    cursor: 'pointer',
                                    appearance: 'none',
                                    border: 'none',
                                    background: 'transparent',
                                    padding: 0,
                                    transition: 'opacity 120ms ease',
                                    '&:hover': { opacity: 0.8 },
                                  }}
                                  onClick={() => {
                                    const parts = (res.type_reference_id || '').split(':');
                                    if (parts.length === 2) {
                                      router.push(
                                        `/automation/${parts[0]}?tab=executions&executionId=${parts[1]}&accountId=${router.query.accountId}`
                                      );
                                    }
                                  }}
                                >
                                  <Chip variant='status' size='xs' tone={tone} dot>
                                    {statusLabel}
                                  </Chip>
                                </Box>
                              );
                            })()}
                            {/* Linked Ticket */}
                            {hasReadAccess(router.query.accountId) && ticketData?.ticket_id ? (
                              <Box
                                component='button'
                                type='button'
                                data-testid='linked-ticket-btn'
                                // The chip is a bare number; say what it is and what a click does.
                                aria-label={`Linked ticket ${ticketData.ticket_id}${ticketData.url ? ', opens in a new tab' : ''}`}
                                title={`Linked ticket ${ticketData.ticket_id}${ticketData.url ? ' — open' : ''}`}
                                sx={{
                                  display: 'inline-flex',
                                  cursor: 'pointer',
                                  appearance: 'none',
                                  border: 'none',
                                  background: 'transparent',
                                  padding: 0,
                                  transition: 'opacity 120ms ease',
                                  '&:hover': { opacity: 0.8 },
                                }}
                                onClick={() => ticketData?.url && window.open(ticketData.url, '_blank', 'noopener,noreferrer')}
                              >
                                <Chip
                                  variant='status'
                                  size='xs'
                                  tone='info'
                                  icon={<TicketIcon iconColor='var(--ds-blue-700)' iconStyle={{ width: '12px', height: '12px' }} />}
                                >
                                  {ticketData?.ticket_id}
                                </Chip>
                              </Box>
                            ) : null}
                          </Box>
                          {/* Postmortem */}
                          {hasWriteAccess(router.query.accountId) && generateRcaVisible ? (
                            <Box sx={{ mr: 'var(--ds-space-2)' }}>
                              <Button
                                tone='secondary'
                                size='xs'
                                onClick={() => handleGenerateRCA()}
                                disabled={!generateRcaVisible || isRcaPolling}
                                data-testid='generate-rca-btn'
                              >
                                {isRcaPolling ? 'Generating postmortem...' : 'Postmortem'}
                              </Button>
                            </Box>
                          ) : null}
                          {/* Resolve Event */}
                          {/* With the remediation loop on, fixes go through the assistant's approvals and resolve in code. */}
                          {!remediationLoopOn && hasWriteAccess(router.query.accountId) && RESOLVABLE_ALERT_KEYS.includes(row?.aggregation_key) ? (
                            <Box sx={{ pr: 'var(--ds-space-2)' }}>
                              <Button
                                tone='secondary'
                                size='xs'
                                composition='icon+text'
                                icon={<TicketIcon iconColor={ds.gray[700]} iconStyle={{ cursor: 'pointer', width: '14px', height: '14px' }} />}
                                onClick={() => setIsTroubleshootFormOpen(true)}
                              >
                                Resolve Event
                              </Button>
                            </Box>
                          ) : null}
                          {/* Refresh Investigation (placed immediately left of the More Actions menu) */}
                          {hasWriteAccess(router.query.accountId) && matchedOptions.some((option) => option?.id === 'AskAiCard') && (
                            <Box sx={{ pr: 'var(--ds-space-1)' }}>
                              <Button
                                tone='secondary'
                                size='xs'
                                composition='icon-only'
                                icon={<RefreshIcon fontSize='small' />}
                                aria-label='Refresh investigation'
                                tooltip='Refresh investigation'
                                tooltipPlacement='left'
                                data-testid='refresh-investigation-btn'
                                disabled={
                                  !(
                                    matchedOptions.find((o) => o.id === 'AskAiCard')?.isCompleted() ||
                                    matchedOptions.find((o) => o.id === 'AskAiCard')?.isFailed() ||
                                    matchedOptions.find((o) => o.id === 'AskAiCard')?.isError()
                                  )
                                }
                                onClick={() => {
                                  const askAiCard = matchedOptions.find((o) => o.id === 'AskAiCard');
                                  askAiCard?.refreshInvestigation?.();
                                }}
                              />
                            </Box>
                          )}
                          {/* More Actions Menu */}
                          <ThreeDotsMenu
                            data-testid='more-actions-btn'
                            menuItems={[
                              ...(isK8s
                                ? [
                                    {
                                      label: 'Knowledge Base',
                                      reactIcon: kbLoading ? <CircularProgress size={16} /> : <IoBookOutline color={ds.gray[700]} size={18} />,
                                      disabled: kbLoading,
                                      action: 'knowledge-base',
                                    },
                                    {
                                      label: 'Event Trend',
                                      reactIcon: <LuChartLine color={ds.gray[700]} size={18} />,
                                      action: 'event-trend',
                                    },
                                  ]
                                : []),
                              ...(hasReadAccess(router.query.accountId) && !ticketData?.ticket_id
                                ? [
                                    {
                                      label: 'Create Ticket',
                                      reactIcon: <TicketIcon iconColor={ds.gray[700]} iconStyle={{ width: '18px', height: '18px' }} />,
                                      action: 'create-ticket',
                                    },
                                  ]
                                : []),
                              ...(hasWriteAccess(router.query.accountId)
                                ? [
                                    {
                                      label: 'Classify Event',
                                      reactIcon: <MdOutlineCategory color={ds.gray[700]} size={18} />,
                                      action: 'classify-event',
                                    },
                                  ]
                                : []),
                              ...(isK8s && hasWriteAccess(router.query.accountId)
                                ? [
                                    {
                                      label: 'Update Event',
                                      icon: EditIcon,
                                      action: 'update-event',
                                    },
                                  ]
                                : []),
                            ]}
                            onMenuClick={(item) => {
                              switch (item.action) {
                                case 'knowledge-base':
                                  handleOpenKB();
                                  break;
                                case 'event-trend':
                                  setShowTrendChart(true);
                                  break;
                                case 'create-ticket':
                                  setIsTicketCreateFormOpen(true);
                                  break;
                                case 'classify-event':
                                  setIsClassifyModalOpen(true);
                                  break;
                                case 'update-event':
                                  setIsUpdateEvent(true);
                                  break;
                              }
                            }}
                            data={{}}
                            menuWidth={200}
                          />
                        </Box>
                      </Box>
                    </Box>
                    {/* Content area */}
                    <Box>
                      <Box
                        sx={{
                          display: 'flex',
                          flexDirection: 'column',
                          position: 'relative',
                          gap: 'var(--ds-space-3)',
                          '& .custom-panel > .MuiBox-root:first-of-type': {
                            padding: 'var(--ds-space-2) 0 var(--ds-space-5) var(--ds-space-6) !important',
                          },
                          '& .ai-custom-panel > .MuiBox-root:first-of-type': {
                            padding: 'var(--ds-space-2) 0 var(--ds-space-5) var(--ds-space-6) !important',
                          },
                        }}
                      >
                        <TabPanel value={activeTab} index={0} className='ai-custom-panel'>
                          <RemediationResolutionCard
                            labels={row?.labels}
                            nbStatus={row?.nb_status}
                            remediation={remediationRes}
                            resolutions={eventResolutions}
                          />
                          {raisedPrResolution &&
                            (() => {
                              const url = raisedPrResolution.type_reference_id;
                              const hasLink = url && /^https?:\/\//.test(url);
                              const failed = String(raisedPrResolution.status).toLowerCase() === 'failed';
                              return (
                                <Box
                                  sx={{
                                    display: 'flex',
                                    alignItems: 'center',
                                    flexWrap: 'wrap',
                                    gap: 'var(--ds-space-2)',
                                    p: 'var(--ds-space-3) var(--ds-space-4)',
                                    mb: 'var(--ds-space-4)',
                                    borderRadius: 'var(--ds-radius-md)',
                                    backgroundColor: failed ? ds.red[100] : ds.green[100],
                                    border: `0.5px solid ${failed ? ds.red[300] : ds.green[300]}`,
                                  }}
                                >
                                  <Typography
                                    sx={{
                                      fontSize: 'var(--ds-text-body-lg)',
                                      color: failed ? ds.red[700] : ds.green[700],
                                      fontWeight: 'var(--ds-font-weight-medium)',
                                    }}
                                  >
                                    {failed
                                      ? `Raising a pull request for the proposed fix failed${
                                          raisedPrResolution.status_message ? `: ${raisedPrResolution.status_message}` : '.'
                                        }`
                                      : hasLink
                                      ? 'A pull request has been raised for the proposed code fix.'
                                      : 'Raising a pull request for the proposed code fix — it will appear here shortly.'}
                                  </Typography>
                                  {!failed && hasLink && (
                                    <Link
                                      href={url}
                                      openInNew
                                      style={{ fontSize: 'var(--ds-text-body-lg)', fontWeight: 'var(--ds-font-weight-semibold)' }}
                                    >
                                      View PR
                                    </Link>
                                  )}
                                </Box>
                              );
                            })()}
                          {loading && <ConversationLoader label='Loading the alert' />}
                          {matchedOptions
                            .filter((option) => option?.id === 'AskAiCard')
                            .map((option) => (
                              // refreshRenderId is part of the key so Refresh Investigation (which bumps it)
                              // remounts the memoized card and restarts its polling useEffect.
                              <AIOrRcaCard key={`ai-card-${option.id}-${option?.refreshRenderId || 0}`} option={option} noPadding />
                            ))}

                          {isK8s && !currentInvestigation?.text && matchedOptions.length > 0 && (
                            <Box sx={{ display: 'flex', flexDirection: 'column' }}>{showReferenceLinks()}</Box>
                          )}
                          {/* The analysis ends by pointing at the fix rather than offering it here — one
                              button, not a label beside a ghost button, and placed above the feedback
                              prompt so it is not the last thing under a question already answered.
                              Deliberately not a copy of the actions: duplicating them would re-fragment
                              the very thing the Remediation tab consolidates. */}
                          {remediationActionCount > 0 && (
                            <>
                              <Divider />
                              <Box sx={{ display: 'flex', mt: ds.space[3], mb: ds.space[2] }}>
                                <Button tone='primary' size='md' trailingAccent={<ArrowForwardRoundedIcon />} onClick={() => setTabValue(3)}>
                                  {`See ${remediationActionCount} way${remediationActionCount === 1 ? '' : 's'} to fix this`}
                                </Button>
                              </Box>
                            </>
                          )}
                          {aiAnalysisFeedback()}
                        </TabPanel>
                        <TabPanel value={activeTab} index={3} className='custom-panel'>
                          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[6] }}>
                            {/* The remediation loop: the assistant plans in the background and asks before every
                                change, so the tab only reads. Card fixes, their undo and the old plan panel are
                                replaced by it; Activity replaces History. */}
                            {remediationLoopOn ? (
                              <RemediationLoopPanel
                                accountId={remediationAccountId}
                                eventId={remediationEventId}
                                fingerprint={row?.fingerprint}
                                nbStatus={row?.nb_status}
                                remediation={remediationRes}
                                resolutions={loopResolutions}
                                labels={row?.labels}
                                alertStartedAt={row?.starts_at || row?.created_at}
                                alertTitle={row?.title}
                                investigation={investigationProgress}
                                assistantName={assistantName}
                                onReload={reloadRemediationLoop}
                                onResolved={() => setLoopResolveConfirmed((n) => n + 1)}
                                onWaitingChange={setLoopPanelWaiting}
                                onOpenEvent={(eventId) => router.push(`/investigate?id=${eventId}&accountId=${remediationAccountId}`)}
                                onOpenChat={({ sessionId, draft, eventId }) =>
                                  sessionId &&
                                  openNubiChat({
                                    accountId: remediationAccountId,
                                    sessionId,
                                    eventId: eventId || row?.id,
                                    ...(draft ? { draft } : {}),
                                  })
                                }
                                // The page's own re-run of this event's investigation (the refresh button by Postmortem).
                                onReinvestigate={
                                  hasWriteAccess(router.query.accountId) && askAiCard?.refreshInvestigation
                                    ? () => askAiCard.refreshInvestigation()
                                    : undefined
                                }
                                reinvestigateDisabled={!(askAiCard?.isCompleted?.() || askAiCard?.isFailed?.() || askAiCard?.isError?.())}
                                moreActions={[
                                  row?.id && {
                                    id: 'remediation-loop-mute',
                                    label: 'Mute this alert…',
                                    disabled: !loopCanMute,
                                    onSelect: () => setLoopMuteRequest((n) => n + 1),
                                  },
                                  row?.id &&
                                    hasReadAccess(row?.cloud_account_id || router.query.accountId) && {
                                      id: 'remediation-loop-run-automation',
                                      label: 'Run an automation…',
                                      onSelect: () => setLoopAutomationRequest((n) => n + 1),
                                    },
                                  hasReadAccess(router.query.accountId) &&
                                    !ticketData?.ticket_id && {
                                      id: 'remediation-loop-create-ticket',
                                      label: 'Create a ticket…',
                                      onSelect: () => setIsTicketCreateFormOpen(true),
                                    },
                                ]}
                                headerExtras={
                                  row?.id ? (
                                    <>
                                      <EventAlertControlsSection
                                        accountId={row?.cloud_account_id || router.query.accountId}
                                        eventId={row.id}
                                        canWrite={hasWriteAccess(row?.cloud_account_id || router.query.accountId)}
                                        alertManagerHref=''
                                        triageRulesHref=''
                                        headingSx={remediationSectionSx}
                                        dialogOnly
                                        muteRequest={loopMuteRequest}
                                        onCanMuteChange={setLoopCanMute}
                                      />
                                      <RunAutomationMenu
                                        accountId={row?.cloud_account_id || router.query.accountId}
                                        eventId={row.id}
                                        canView={hasReadAccess(row?.cloud_account_id || router.query.accountId)}
                                        canRun={hasWriteAccess(row?.cloud_account_id || router.query.accountId)}
                                        onCreateAutomation={() => setShowTemplatesModal(true)}
                                        onTriggered={handleAutomationTriggered}
                                        refreshKey={automationListRefreshKey}
                                        runRequest={automationRunRequest}
                                        onRunRequestHandled={clearAutomationRunRequest}
                                        openRequest={loopAutomationRequest}
                                        hideTrigger
                                      />
                                    </>
                                  ) : null
                                }
                              />
                            ) : null}
                            {/* What has already been done, before what can be done next. The only record of
                                it was History, at the very bottom of the tab under the plan and the
                                automations — so someone arriving at an event that had already been acted on
                                read a list of things to try and no sign that any of them had run. */}
                            {!remediationLoopOn &&
                              eventResolutions.length > 0 &&
                              (() => {
                                // Rows arrive ordered updated_at desc, so the first is the latest attempt.
                                const latest = eventResolutions[0];
                                const outcome = describeResolution(latest);
                                const prLink =
                                  latest?.type === 'PullRequest' &&
                                  typeof latest?.type_reference_id === 'string' &&
                                  /^https?:\/\//.test(latest.type_reference_id)
                                    ? latest.type_reference_id
                                    : null;
                                const earlier = eventResolutions.length - 1;
                                const captionSx = { fontSize: ds.text.caption, color: ds.gray[600] };
                                return (
                                  <Box
                                    sx={{
                                      display: 'flex',
                                      flexDirection: 'column',
                                      gap: ds.space[1],
                                      p: `${ds.space[3]} ${ds.space[4]}`,
                                      borderRadius: ds.radius.sm,
                                      backgroundColor: ds.gray[100],
                                      border: `1px solid ${ds.gray[200]}`,
                                    }}
                                  >
                                    {/* What ran, then who ran it and when — the two questions "Command · 1m ago"
                                        left unanswered. A command's own text is the only honest name for it. */}
                                    <Box sx={{ display: 'flex', alignItems: 'center', flexWrap: 'wrap', gap: ds.space[2] }}>
                                      {/* "Already done" above a Failed or Running label claimed the opposite of what the label said. */}
                                      <Text value={latest?.status === 'Success' ? 'Already done' : 'Last attempt'} sx={captionSx} />
                                      <Label tone={outcome.tone} text={outcome.label} size='sm' />
                                      <Text
                                        value={remediationRunLabel(latest, matchedOptions)}
                                        sx={{ fontSize: ds.text.small, fontWeight: ds.weight.semibold, wordBreak: 'break-word' }}
                                      />
                                      {prLink && (
                                        <Link href={prLink} openInNew style={{ fontSize: ds.text.small, whiteSpace: 'nowrap' }}>
                                          View PR
                                        </Link>
                                      )}
                                    </Box>
                                    <Box sx={{ display: 'flex', alignItems: 'center', flexWrap: 'wrap', gap: ds.space[2] }}>
                                      <Text value={<Datetime value={latest.updated_at || latest.created_at} />} sx={captionSx} />
                                      {outcome.actor && <Text value={`· ${outcome.actor}`} sx={captionSx} />}
                                      {/* "Done" alone means dispatched; this says the cluster was read back. */}
                                      {outcome.verified && <Text value='· change confirmed on the cluster' sx={captionSx} />}
                                      {/* A pointer to the full chronology below, not a second copy of it. */}
                                      {earlier > 0 && (
                                        <Text value={`· +${earlier} earlier ${earlier === 1 ? 'attempt' : 'attempts'} below`} sx={captionSx} />
                                      )}
                                    </Box>
                                  </Box>
                                );
                              })()}

                            {/* What fixed past incidents with the same root cause, from the Similar incidents search. */}
                            <PastFixes fixes={pastFixes} headingSx={remediationSectionSx} />

                            {!remediationLoopOn &&
                              remediationRows.length === 0 &&
                              previousRuns.length === 0 &&
                              !hasAlertControls &&
                              pastFixes.length === 0 &&
                              assistantHasNothingToAdd && (
                                <Text value='No fixes are available for this event yet.' sx={{ fontSize: ds.text.bodyLg, color: ds.gray[600] }} />
                              )}

                            {!remediationLoopOn && remediationRows.length > 0 && (
                              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
                                <Text value='What you can do' sx={remediationSectionSx} />
                                {/* One bordered list, one row per action, so a fix that is ready to run and
                                    one that already ran read as the same kind of thing. Previously a heavy
                                    button sat inline beside plain status text and they looked unrelated. */}
                                <Box
                                  sx={{
                                    border: `1px solid ${ds.gray[200]}`,
                                    borderRadius: ds.radius.sm,
                                    overflow: 'hidden',
                                  }}
                                >
                                  {remediationRows.map((resolvableOption, actionIndex) => {
                                    const resolution = isK8s ? getResolutionForCard(resolvableOption.id) : undefined;
                                    const outcome = resolution ? describeResolution(resolution) : null;
                                    const settled = resolution && resolution.status !== 'Failed';
                                    const prUrl =
                                      resolution?.type === 'PullRequest' &&
                                      typeof resolution?.type_reference_id === 'string' &&
                                      /^https?:\/\//.test(resolution.type_reference_id)
                                        ? resolution.type_reference_id
                                        : null;
                                    return (
                                      <Box
                                        key={`action-${resolvableOption.id}`}
                                        sx={{
                                          display: 'flex',
                                          alignItems: 'center',
                                          justifyContent: 'space-between',
                                          gap: ds.space[4],
                                          flexWrap: 'wrap',
                                          p: ds.space[4],
                                          borderTop: actionIndex === 0 ? 'none' : `1px solid ${ds.gray[200]}`,
                                        }}
                                      >
                                        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], minWidth: 0 }}>
                                          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }}>
                                            <Text
                                              value={
                                                resolvableOption.choosesTarget
                                                  ? describeChoiceTitle(resolvableOption.id, resolvableOption.text)
                                                  : describeActionTitle(resolvableOption.id, resolvableOption.text, resolvableOption.actionSubject)
                                              }
                                              sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium }}
                                            />
                                            {/* Whether this removes the cause or only restores service —
                                                the distinction the remediation panel already draws for
                                                Nubi's actions, applied to these too. */}
                                            {(() => {
                                              // Once it has run, what happened (Done, recurred since) is the answer; a
                                              // "Fix" chip beside "this did not stop it" contradicts it.
                                              const kind = settled ? null : describeActionKind(resolvableOption.id);
                                              return kind ? <Label tone={kind.tone} text={kind.text} size='sm' tooltip={kind.help} /> : null;
                                            })()}
                                          </Box>
                                          {/* What it acts on and what it will do, before it is done — the
                                              confirmation dialog shows a diff but never mentions the
                                              rolling restart. The subject line (when the change landed,
                                              what it touched) stays once the action has run. */}
                                          {(() => {
                                            // With several changes to pick from, the dialog states the effect beside the pick.
                                            const effect =
                                              settled || resolvableOption.choosesTarget ? null : describeActionEffect(resolvableOption.id);
                                            const detail = resolvableOption.actionDetail;
                                            // The effect is a sentence on its own; after the detail it continues the line.
                                            const line = [detail, effect && detail ? effect.charAt(0).toLowerCase() + effect.slice(1) : effect]
                                              .filter(Boolean)
                                              .join(' · ');
                                            if (resolvableOption.checksRollback && !settled) {
                                              return (
                                                <RollbackActionDetail
                                                  accountId={row?.cloud_account_id}
                                                  eventId={row?.id}
                                                  changeEventId={resolvableOption.rollbackChoices?.[0]?.changeEventId || ''}
                                                  line={line}
                                                  blockedLine={resolvableOption.blockedActionDetail}
                                                />
                                              );
                                            }
                                            return line ? <Text value={line} sx={{ fontSize: ds.text.caption, color: ds.gray[600] }} /> : null;
                                          })()}
                                          {outcome?.isSlow && (
                                            <Text
                                              value='Taking longer than expected — it may still complete.'
                                              sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}
                                            />
                                          )}
                                          {resolution?.status === 'Failed' && (
                                            <Text
                                              value={
                                                attemptsByCard[resolvableOption.id] > 1
                                                  ? `Tried ${
                                                      attemptsByCard[resolvableOption.id]
                                                    } times on this event, most recently failed — the reason is in the history below.`
                                                  : 'Last attempt failed — the reason is in the history below.'
                                              }
                                              sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}
                                            />
                                          )}
                                          {/* "Done" says the action ran, not that the problem stopped. This
                                              is the only evidence available without asking a human. */}
                                          {resolution?.status === 'Success' && (
                                            <RecurrenceSince
                                              accountId={row?.cloud_account_id || router.query.accountId}
                                              fingerprint={row?.fingerprint}
                                              since={resolution.updated_at || resolution.created_at}
                                            />
                                          )}
                                        </Box>

                                        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexShrink: 0 }}>
                                          {/* A settled action shows what happened instead of a button; a failed
                                              one keeps its button so the retry is one click, not a hunt. */}
                                          {settled ? (
                                            <>
                                              <Label tone={outcome.tone} text={outcome.label} size='sm' />
                                              <Text
                                                value={<Datetime value={resolution.updated_at || resolution.created_at} />}
                                                sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}
                                              />
                                              {outcome.actor && (
                                                <Text value={`· ${outcome.actor}`} sx={{ fontSize: ds.text.caption, color: ds.gray[600] }} />
                                              )}
                                              {prUrl && (
                                                <Link href={prUrl} openInNew style={{ fontSize: ds.text.small, whiteSpace: 'nowrap' }}>
                                                  View PR
                                                </Link>
                                              )}
                                              {/* Only shown where the attempt recorded how to put things back. An action
                                                  that recorded nothing — a restart, a PVC resize — offers no button rather
                                                  than one that would fail. */}
                                              {(() => {
                                                const undoable = describeUndo(resolution, resolvableOption.id, resolvableOption);
                                                return undoable ? (
                                                  <Button
                                                    tone='secondary'
                                                    size='sm'
                                                    loading={undoingCardId === resolvableOption.id}
                                                    disabled={!!undoingCardId}
                                                    onClick={(e) => {
                                                      e.stopPropagation();
                                                      // Opens the review step rather than mutating the workload — an undo
                                                      // is a rollout, and one click was too few to ask for it.
                                                      setPendingUndo({
                                                        cardId: resolvableOption.id,
                                                        actionTitle: describeActionTitle(
                                                          resolvableOption.id,
                                                          resolvableOption.text,
                                                          resolvableOption.actionSubject
                                                        ),
                                                        target: describeUndoTarget(resolvableOption, row),
                                                        ...undoable,
                                                      });
                                                    }}
                                                  >
                                                    {undoable.label}
                                                  </Button>
                                                ) : null;
                                              })()}
                                            </>
                                          ) : resolvableOption.id === 'AskAiCard' ? (
                                            /* The same panel the analysis renders under the diff, not this card's
                                               older raise-PR modal: one confirmation step for the code fix, with
                                               the guidance field, wherever it is started from. */
                                            <EventRaisePrPanel
                                              data={resolvableOption.buildResolveData()}
                                              repoUrl={resolvableOption.aiData?.source_details?.[ANNOTATIONS.WORKLOAD_GIT_REPO]}
                                              filePath={
                                                resolvableOption.aiData?.source_updates?.file_path ||
                                                resolvableOption.aiData?.file_details?.files?.[0]?.file_path
                                              }
                                              gitDiff={resolvableOption.aiData?.source_updates?.gitDiff}
                                              sx={{ mt: 0 }}
                                            />
                                          ) : (
                                            <Button
                                              tone='primary'
                                              size='sm'
                                              trailingAccent={<ArrowForwardRoundedIcon />}
                                              onClick={(e) => {
                                                e.stopPropagation();
                                                setOpenResolveComponentId(resolvableOption.id);
                                              }}
                                            >
                                              {resolution?.status === 'Failed' ? 'Retry' : 'Review & run'}
                                            </Button>
                                          )}
                                        </Box>
                                      </Box>
                                    );
                                  })}
                                </Box>
                              </Box>
                            )}

                            {/* Acting on the alert itself: mute it in the product, or change the rule
                                where it is defined. Below the fixes, because for a real fault the fix
                                comes first; not a remediation row, because a mute stops nothing. */}
                            {!remediationLoopOn &&
                              row?.id &&
                              (() => {
                                const alertAccountId = row?.cloud_account_id || router.query.accountId;
                                const detailsPrefix = isCloud ? '/cloud-account/details' : '/kubernetes/details';
                                return (
                                  <EventAlertControlsSection
                                    accountId={alertAccountId}
                                    eventId={row.id}
                                    canWrite={hasWriteAccess(alertAccountId)}
                                    alertManagerHref={`${detailsPrefix}/${alertAccountId}?name=${encodeURIComponent(
                                      row?.aggregation_key || ''
                                    )}#monitoring/alert-manager`}
                                    triageRulesHref={`${detailsPrefix}/${alertAccountId}#events/triage-rules`}
                                    headingSx={remediationSectionSx}
                                    onVisibilityChange={setHasAlertControls}
                                  />
                                );
                              })()}

                            {/* Automations are remediation too: running one changes the system and
                                writes a WorkflowExecution resolution, so it appears in History
                                alongside everything else. Its own section, not a row inside the card
                                fixes: gating it on remediationActionCount hid every saved workflow on
                                events that have no card fix, which the toolbar entry point it replaced
                                never did. */}
                            {!remediationLoopOn && row?.id && (
                              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
                                <Text value='Run an automation' sx={remediationSectionSx} />
                                <Box
                                  sx={{
                                    border: `1px solid ${ds.gray[200]}`,
                                    borderRadius: ds.radius.sm,
                                    overflow: 'hidden',
                                  }}
                                >
                                  <Box
                                    sx={{
                                      display: 'flex',
                                      alignItems: 'center',
                                      justifyContent: 'space-between',
                                      gap: ds.space[4],
                                      flexWrap: 'wrap',
                                      p: ds.space[4],
                                    }}
                                  >
                                    <Text value='Your saved workflows, run against this event' sx={{ fontSize: ds.text.body, color: ds.gray[600] }} />
                                    <Box sx={{ flexShrink: 0 }}>
                                      <RunAutomationMenu
                                        accountId={row?.cloud_account_id || router.query.accountId}
                                        eventId={row.id}
                                        canView={hasReadAccess(row?.cloud_account_id || router.query.accountId)}
                                        canRun={hasWriteAccess(row?.cloud_account_id || router.query.accountId)}
                                        onCreateAutomation={() => setShowTemplatesModal(true)}
                                        onTriggered={handleAutomationTriggered}
                                        refreshKey={automationListRefreshKey}
                                        runRequest={automationRunRequest}
                                        onRunRequestHandled={clearAutomationRunRequest}
                                      />
                                    </Box>
                                  </Box>
                                  {/* The runs themselves, in the card body: the dropdown badge only said
                                      how many there were, so reading them meant opening the menu. Each row
                                      links straight to that execution. */}
                                  <EventAutomationRunsList
                                    accountId={row?.cloud_account_id || router.query.accountId}
                                    eventId={row.id}
                                    refreshKey={automationRunsRefreshKey}
                                  />
                                </Box>
                              </Box>
                            )}

                            {/* Filing a ticket routes the problem to a person; it does not change the
                                system. Same tab so there is one place to act, separate group so it never
                                reads as a fix while someone is scanning for one. */}
                            {!remediationLoopOn && hasReadAccess(router.query.accountId) && !ticketData?.ticket_id && (
                              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
                                <Text value='Hand it on' sx={remediationSectionSx} />
                                <Box
                                  sx={{
                                    display: 'flex',
                                    alignItems: 'center',
                                    justifyContent: 'space-between',
                                    gap: ds.space[4],
                                    flexWrap: 'wrap',
                                    p: ds.space[4],
                                    border: `1px solid ${ds.gray[200]}`,
                                    borderRadius: ds.radius.sm,
                                  }}
                                >
                                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], minWidth: 0 }}>
                                    <Text value='Create a ticket' sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium }} />
                                    <Text
                                      value={
                                        baseTitle
                                          ? `Track this event outside ${baseTitle}. Does not change the system.`
                                          : 'Track this event externally. Does not change the system.'
                                      }
                                      sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}
                                    />
                                  </Box>
                                  <Button tone='secondary' size='sm' onClick={() => setIsTicketCreateFormOpen(true)}>
                                    Create ticket
                                  </Button>
                                </Box>
                              </Box>
                            )}

                            {/* The generated plan: hypotheses with runnable commands. It used to sit
                                midway down the Analysis tab, a second remediation surface competing with
                                the fixes below it. */}
                            {/* Not gated on isK8s: the panel shipped K8s-only, but generate is
                                provider-agnostic (it reuses the investigation text, which cloud events
                                have too) and #35503 gave execute a credentialed path for aws/az/gcloud.
                                The gate was the only thing keeping cloud accounts off the feature. */}
                            {remediationPlanKey && showLegacyRemediation ? (
                              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
                                <Text value={`Suggested by ${toAssistantLabel(assistantName)}`} sx={remediationSectionSx} />
                                <RemediationPanel
                                  key={`remediation-${remediationPlanKey}`}
                                  accountId={remediationAccountId}
                                  eventId={remediationEventId}
                                  nbStatus={row?.nb_status}
                                  savedPlan={remediationPlan}
                                  savedPlanReady={remediationPlanReady}
                                  onPlanChange={handleRemediationPlanChange}
                                  resolutions={eventResolutions}
                                />
                              </Box>
                            ) : null}

                            {!remediationLoopOn && previousRuns.length > 0 && (
                              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
                                <Text value={`History (${previousRuns.reduce((n, g) => n + g.count, 0)})`} sx={remediationSectionSx} />
                                <Box
                                  sx={{
                                    border: `1px solid ${ds.gray[200]}`,
                                    borderRadius: ds.radius.sm,
                                    overflow: 'hidden',
                                  }}
                                >
                                  {previousRuns.map(({ key, label, run, count }, runIndex) => {
                                    const outcome = describeResolution(run);
                                    const runLink =
                                      typeof run.type_reference_id === 'string' && /^https?:\/\//.test(run.type_reference_id)
                                        ? run.type_reference_id
                                        : null;
                                    const message = run.status_message === 'Configuring' ? '' : readableStatusMessage(run.status_message);
                                    return (
                                      <Box
                                        key={`run-${key}`}
                                        sx={{
                                          display: 'flex',
                                          alignItems: 'flex-start',
                                          gap: ds.space[3],
                                          p: ds.space[4],
                                          borderTop: runIndex === 0 ? 'none' : `1px solid ${ds.gray[200]}`,
                                        }}
                                      >
                                        <Box sx={{ flexShrink: 0, pt: ds.space[0] }}>
                                          <Label tone={outcome.tone} text={outcome.label} size='sm' />
                                        </Box>
                                        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], minWidth: 0, flex: 1 }}>
                                          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }}>
                                            <Text value={label} sx={{ fontSize: ds.text.small, fontWeight: ds.weight.semibold }} />
                                            {/* Repeating a failing action is the pattern this list exists to
                                                interrupt, so the count is stated rather than implied by rows. */}
                                            {count > 1 && (
                                              <Text value={`tried ${count} times`} sx={{ fontSize: ds.text.caption, color: ds.gray[600] }} />
                                            )}
                                            {runLink && (
                                              <Link href={runLink} openInNew style={{ fontSize: ds.text.small, whiteSpace: 'nowrap' }}>
                                                Open
                                              </Link>
                                            )}
                                          </Box>
                                          {message && (
                                            <Text value={message} showAutoEllipsis sx={{ fontSize: ds.text.caption, color: ds.gray[700] }} />
                                          )}
                                        </Box>
                                        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexShrink: 0 }}>
                                          <Text
                                            value={<Datetime value={run.updated_at || run.created_at} />}
                                            sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}
                                          />
                                          {outcome.actor && <Text value={outcome.actor} sx={{ fontSize: ds.text.caption, color: ds.gray[600] }} />}
                                        </Box>
                                      </Box>
                                    );
                                  })}
                                </Box>
                              </Box>
                            )}

                            {!remediationLoopOn &&
                              remediationRows
                                .filter((option) => option.id === openResolveComponentId)
                                .map((option) => {
                                  const ResolveComponent = option?.getResolveComponent?.();
                                  return ResolveComponent ? (
                                    <ResolveComponent key={`resolve-${option.id}`} open={true} onCloseComponent={handleCloseResolveComponent} />
                                  ) : null;
                                })}
                          </Box>
                        </TabPanel>
                        <TabPanel value={activeTab} index={4} className='custom-panel'>
                          <SimilarIncidentsPanel state={similarIncidents} canSearch={!!remediationPlanKey} />
                        </TabPanel>
                        <TabPanel value={activeTab} index={1} className='custom-panel'>
                          <Box sx={{ display: 'flex', flexDirection: 'column' }}>
                            {matchedOptions
                              .filter((option) => option?.id !== 'AskAiCard' && option?.id !== 'RCACard')
                              .map((option, index) => (
                                <div key={`${getCardKey(option)}-${option?.refreshRenderId || 0}`} data-card-index={index}>
                                  <CollapsableCard
                                    idx={getCardKey(option)}
                                    icon={option?.icon}
                                    text={option?.text}
                                    highlightsData={option?.getHighLightsData?.() ?? []}
                                    contentComponents={option?.getContentComponents?.() ?? []}
                                    onCardClick={handleCardClick}
                                    collapsedObj={collapsedObj}
                                    expandedCardIndex={openCardKey}
                                    isBeta={option?.isBeta}
                                    newUI
                                    maxWidth='100%'
                                    eventResolution={isK8s ? getResolutionForCard(option?.id) : undefined}
                                    sourceWorkflow={option?.sourceWorkflow}
                                    authoredByAutomation={option?.authoredByAutomation}
                                  />
                                </div>
                              ))}
                            {(currentInvestigation?.text || isGeneratingCards) && (
                              <Card elevation='flat' sx={{ textAlign: 'center' }}>
                                <ConversationLoader
                                  label={currentInvestigation?.text ? `Loading ${currentInvestigation.text}` : 'Loading evidence'}
                                />
                              </Card>
                            )}
                          </Box>
                        </TabPanel>
                        <TabPanel value={activeTab} index={2} className='custom-panel'>
                          {matchedOptions
                            .filter((option) => option?.id === 'RCACard')
                            .map((option) => (
                              <AIOrRcaCard key={`ai-card-${option?.id || option?.text}-${option?.refreshRenderId || 0}`} option={option} noPadding />
                            ))}
                        </TabPanel>
                      </Box>
                    </Box>
                    {row?.id &&
                      matchedOptions.some((option) => option?.id === 'AskAiCard') &&
                      !matchedOptions.find((option) => option?.id === 'AskAiCard')?.errorMessage && (
                        <Box
                          sx={{
                            position: 'sticky',
                            bottom: 'var(--ds-space-4)',
                            alignSelf: 'flex-end',
                            mt: 'auto',
                            pr: 'var(--ds-space-2)',
                            zIndex: 9,
                          }}
                        >
                          <Button
                            tone='primary'
                            size='md'
                            composition='icon+text'
                            icon={<SafeIcon src={getNubiIconUrl()} alt={assistantName} width={20} height={20} />}
                            iconPlacement='start'
                            disabled={!row.fingerprint}
                            onClick={() => {
                              if (row.fingerprint) {
                                // Same conversation the full page would have opened, in the
                                // global drawer — the investigation stays on screen behind it.
                                openNubiChat({
                                  accountId: row.cloud_account_id || router.query.accountId,
                                  sessionId: `event-${row.fingerprint}`,
                                  eventId: row.id,
                                });
                              }
                            }}
                            data-testid='continue-with-analysis-btn'
                            sx={{
                              borderRadius: 'var(--ds-radius-pill)',
                              boxShadow: '0 6px 16px rgba(15, 23, 42, 0.24)',
                            }}
                          >
                            Ask a follow up
                          </Button>
                        </Box>
                      )}
                  </>
                ) : (
                  showDemoMessage && (
                    <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'center', height: '100%' }}>
                      <Box
                        sx={{
                          display: 'flex',
                          flexDirection: 'column',
                          alignItems: 'center',
                          justifyContent: 'center',
                          textAlign: 'center',
                          backgroundColor: ds.background[100],
                          gap: 'var(--ds-space-3)',
                          width: '100%',
                          height: ds.space.mul(1, 45),
                        }}
                      >
                        <Button
                          tone='primary'
                          size='lg'
                          composition='text+icon'
                          icon={<ArrowForwardRoundedIcon />}
                          loading={loading}
                          disabled={row && Object.keys(row).length == 0}
                          onClick={() => {
                            setIsRenderInvestigationCard(true);
                            setTabValue(1);
                          }}
                        >
                          {`Ask ${assistantName} for Investigation`}
                        </Button>
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-body-lg)',
                            color: ds.gray[500],
                            lineHeight: ds.space.mul(0, 9),
                            fontWeight: 'var(--ds-font-weight-regular)',
                            width: '35%',
                          }}
                        >
                          Get a troubleshooting checklist to find the issue&apos;s root cause and key contributing factors.
                        </Typography>
                      </Box>
                    </Box>
                  )
                )}
              </Box>
            </Box>
          </>
        )}
      </Box>
      <UndoConfirmDialog
        open={!!pendingUndo}
        onClose={() => setPendingUndo(null)}
        loading={!!undoingCardId}
        label={pendingUndo?.label}
        actionTitle={pendingUndo?.actionTitle}
        target={pendingUndo?.target}
        preview={pendingUndo?.preview}
        onConfirm={() => {
          const pending = pendingUndo;
          setPendingUndo(null);
          if (pending) handleUndo(pending.cardId, pending.payload);
        }}
      />
    </>
  );
};

Investigate.propTypes = {};

export default withAccountGuard(Investigate, { hideContent: true });
